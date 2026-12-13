// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package xar

import (
	"bytes"
	"compress/zlib"
	"encoding/xml"
	"fmt"
	"io"
	"path"
	"sort"
	"strconv"
	"strings"
)

// The <type> values XAR records. Anything else — fifo, socket, a device node —
// is kept in the tree as kindOther so that it is visible to ListDir and refused
// by ReadFile, rather than silently becoming an empty regular file.
const (
	typeFile      = "file"
	typeDirectory = "directory"
	typeSymlink   = "symlink"
	typeHardlink  = "hardlink"
)

// kind is what an entry is.
type kind uint8

const (
	kindFile kind = iota
	kindDir
	kindSymlink
	kindOther
)

// POSIX st_mode type bits, ORed into the permission bits <mode> carries.
//
// os.FileMode is the wrong shape for filesystem.Stat, which carries a uint16:
// os.ModeDir is 1<<31, so narrowing an os.FileMode to uint16 throws every type
// bit away and leaves a directory unable to say it is one.
const (
	modeDir     = 0o040000
	modeRegular = 0o100000
	modeSymlink = 0o120000
	modeFIFO    = 0o010000
	modePerm    = 0o007777
)

// --- The XML shape of the table of contents. ---
//
// Every field below binds to a DIRECT CHILD of its element, which is what
// keeps <ea> out of the way. An extended attribute is a sibling of <data>
// carrying its own <offset>, <length>, <size>, <encoding> and <name>, so a
// reader that searches a <file> subtree for those names picks up an xattr's
// heap location as the file's data and an xattr's name as the file's name.
// Binding to direct children makes that structurally impossible rather than
// merely unlikely.

type xmlArchive struct {
	XMLName xml.Name `xml:"xar"`
	TOC     xmlTOC   `xml:"toc"`
}

type xmlTOC struct {
	Files []xmlFile `xml:"file"`
}

type xmlFile struct {
	ID   uint64   `xml:"id,attr"`
	Name string   `xml:"name"`
	Type xmlType  `xml:"type"`
	Mode string   `xml:"mode"`
	Link string   `xml:"link"`
	Data *xmlData `xml:"data"`
	// Directories nest their children as further <file> elements. There is no
	// path string anywhere in a XAR table of contents, so this nesting IS the
	// directory tree and a path exists only once it has been walked.
	Files []xmlFile `xml:"file"`
}

type xmlData struct {
	// Offset is relative to the START OF THE HEAP, not to the archive.
	Offset int64 `xml:"offset"`
	// Length is how many bytes the member occupies in the heap, encoded.
	Length int64 `xml:"length"`
	// Size is the member's length once decoded. For a stored member the two
	// are equal; for a compressed one Size is the larger.
	Size     int64       `xml:"size"`
	Encoding xmlEncoding `xml:"encoding"`
	// Archived is the digest of the member as it sits in the heap, Extracted the
	// digest of the decoded bytes.
	Archived  xmlChecksum `xml:"archived-checksum"`
	Extracted xmlChecksum `xml:"extracted-checksum"`
}

// xmlChecksum is <archived-checksum style="sha1">hex</archived-checksum>.
type xmlChecksum struct {
	Style string `xml:"style,attr"`
	Hex   string `xml:",chardata"`
}

// String is the type's text, so the refusal messages that name it read as they
// did when <type> was a plain string.
func (t xmlType) String() string { return t.Value }

// xmlType is <type>: its text names the kind, and for a hard link the link
// attribute holds the id of the member whose data it shares ("original" on the
// first of a set, whose text is "hardlink" too but which carries the data).
type xmlType struct {
	Value string `xml:",chardata"`
	Link  string `xml:"link,attr"`
}

type xmlEncoding struct {
	Style string `xml:"style,attr"`
}

// entry is one decoded member of the archive.
type entry struct {
	name string
	path string
	id   uint64
	kind kind
	perm uint16
	link string

	// style is the encoding style string; stored(style) decides whether the
	// heap bytes can be served directly.
	style string
	// offset is relative to the heap start; length is the encoded extent in
	// the heap; size is the decoded length.
	offset, length, size int64
	// archived and extracted are the digests the archive declares, if any.
	archived, extracted xmlChecksum

	// hardOf is the id a hard link points at; hard is set for such an entry.
	hard   bool
	hardOf uint64

	children []*entry
}

// readTOC decompresses and parses the table of contents.
func readTOC(r io.ReaderAt, h *header, maxEntries int) (*xmlArchive, error) {
	raw := io.NewSectionReader(r, int64(h.headerSize), int64(h.tocCompressed))
	zr, err := zlib.NewReader(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: table of contents is not a zlib stream: %w", ErrCorrupt, err)
	}
	defer zr.Close()

	// Read exactly the declared uncompressed length, then require the stream to
	// be finished. The declaration is used as a HARD BOUND, not as a hint: it
	// caps the allocation before any of the archive's own data is trusted, and
	// checking it also catches a header whose two TOC lengths disagree with the
	// bytes between them.
	buf := make([]byte, h.tocUncompressed)
	if _, err := io.ReadFull(zr, buf); err != nil {
		return nil, fmt.Errorf("%w: table of contents is shorter than the declared %d bytes: %w",
			ErrCorrupt, h.tocUncompressed, err)
	}
	if n, err := zr.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		return nil, fmt.Errorf("%w: table of contents is longer than the declared %d bytes",
			ErrCorrupt, h.tocUncompressed)
	}

	// Count the <file> elements BEFORE xml.Unmarshal builds a struct for each.
	// Unmarshal costs about thirty bytes of heap per byte of XML, so a 64 MiB
	// table of contents of minimal entries is two gigabytes; the count is a
	// byte scan, and it cannot undercount: an element named file is "<file"
	// followed by white space, '>' or '/'.
	if n := countFileElements(buf); n > maxEntries {
		return nil, fmt.Errorf("%w: the table of contents holds %d entries, the limit is %d",
			ErrTooLarge, n, maxEntries)
	}

	var arc xmlArchive
	if err := xml.Unmarshal(buf, &arc); err != nil {
		return nil, fmt.Errorf("%w: table of contents XML: %w", ErrCorrupt, err)
	}
	return &arc, nil
}

// countFileElements counts the "<file" start tags in a table of contents.
func countFileElements(b []byte) int {
	n := 0
	for {
		i := bytes.Index(b, []byte("<file"))
		if i < 0 || i+5 >= len(b) {
			return n
		}
		switch b[i+5] {
		case ' ', '\t', '\r', '\n', '>', '/':
			n++
		}
		b = b[i+5:]
	}
}

const (
	// maxPathLen is the longest path accepted: Linux's PATH_MAX. A path longer
	// than that cannot be extracted anywhere. It matters for memory because every
	// entry stores its whole path: a chain of D directories with names of L bytes
	// holds L*D*D/2 bytes of paths, and the encoding/xml depth limit of 10000
	// lets a 9 KiB archive ask for gigabytes.
	maxPathLen = 4096

	// maxPathBytes bounds all the stored paths together: wide trees of long paths
	// each pass maxPathLen and still add up.
	maxPathBytes = 256 << 20
)

// treeLimits is what buildTree has spent so far.
type treeLimits struct {
	heap, size   int64
	pathBytes    int
	maxPathBytes int
}

// buildTree turns the nested <file> elements into an entry tree rooted at a
// synthetic directory, and indexes every entry by its absolute path.
func buildTree(arc *xmlArchive, heap, size int64) (*entry, map[string]*entry, error) {
	root := &entry{name: "", path: "/", kind: kindDir, perm: 0o755}
	index := map[string]*entry{"/": root}
	if err := addChildren(root, arc.TOC.Files, index, &treeLimits{heap: heap, size: size, maxPathBytes: maxPathBytes}); err != nil {
		return nil, nil, err
	}
	if err := resolveHardLinks(index); err != nil {
		return nil, nil, err
	}
	return root, index, nil
}

// resolveHardLinks gives every hard link the data of the member it names. A
// reader that left them alone would see every name but the first of a set as an
// empty file. The target must be an ordinary file and not itself a link, which
// also makes a cycle unrepresentable. Ids are the archive's own and may repeat;
// the first member in path order wins, so the answer does not depend on map
// iteration order.
func resolveHardLinks(index map[string]*entry) error {
	byID := make(map[uint64]entry)
	var links []*entry
	paths := make([]string, 0, len(index))
	for p := range index {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		e := index[p]
		switch {
		case e.hard:
			links = append(links, e)
		case e.kind == kindFile:
			if _, ok := byID[e.id]; !ok {
				byID[e.id] = *e
			}
		}
	}
	for _, l := range links {
		o, ok := byID[l.hardOf]
		if !ok {
			return fmt.Errorf("%w: %q is a hard link to id %d, which is not a file of the archive",
				ErrCorrupt, l.path, l.hardOf)
		}
		l.style, l.offset, l.length, l.size = o.style, o.offset, o.length, o.size
		l.archived, l.extracted = o.archived, o.extracted
	}
	return nil
}

// addChildren converts one level of <file> elements into children of parent,
// recursing into the nesting to build each path.
func addChildren(parent *entry, files []xmlFile, index map[string]*entry, lim *treeLimits) error {
	heap, size := lim.heap, lim.size
	seen := make(map[string]bool, len(files))
	for i := range files {
		f := &files[i]
		if err := checkName(f.Name); err != nil {
			return err
		}
		// Checked on the arithmetic, before path.Join allocates the string.
		n := len(parent.path) + len(f.Name)
		if parent.path != "/" {
			n++ // the separator; the root's path already ends in one
		}
		if n > maxPathLen || lim.pathBytes+n > lim.maxPathBytes {
			return fmt.Errorf("%w: the path under %q is %d bytes, limits are %d per path and %d in all",
				ErrTooLarge, parent.path, n, maxPathLen, lim.maxPathBytes)
		}
		lim.pathBytes += n
		if seen[f.Name] {
			// Two members with one name in one directory. Extracting the
			// archive would write one over the other, so the archive is
			// refused rather than silently resolved one way.
			return fmt.Errorf("%w: %q appears twice in %q", ErrCorrupt, f.Name, parent.path)
		}
		seen[f.Name] = true

		e := &entry{
			name: f.Name,
			path: path.Join(parent.path, f.Name),
			id:   f.ID,
			kind: kindOf(f.Type.Value),
			link: f.Link,
		}
		if t := strings.TrimSpace(f.Type.Value); t == typeHardlink {
			// The reference xar writes the first member of a set as
			// <type link="original">hardlink</type>, which carries the data and
			// is an ordinary file; the others name that member's id. A member
			// with no link attribute is skipped by the reference and is left
			// as an unreadable "other" here.
			switch l := strings.TrimSpace(f.Type.Link); l {
			case "":
			case "original":
				e.kind = kindFile
			default:
				id, err := strconv.ParseUint(l, 10, 64)
				if err != nil {
					return fmt.Errorf("%w: %q is a hard link with link %q", ErrCorrupt, e.path, f.Type.Link)
				}
				e.kind, e.hard, e.hardOf = kindFile, true, id
			}
		}
		perm, err := parseMode(f.Mode)
		if err != nil {
			return fmt.Errorf("%w: %q: %w", ErrCorrupt, e.path, err)
		}
		e.perm = perm

		// An absent <data> is how XAR spells an empty file: not <size>0</size>
		// but no element at all. Directories and symlinks have none either, so
		// the zero values below are right for all three.
		if f.Data != nil {
			e.style = f.Data.Encoding.Style
			e.offset, e.length, e.size = f.Data.Offset, f.Data.Length, f.Data.Size
			e.archived, e.extracted = f.Data.Archived, f.Data.Extracted
			if err := checkExtent(e, heap, size); err != nil {
				return err
			}
		}

		parent.children = append(parent.children, e)
		index[e.path] = e

		// Nesting is how XAR spells a directory, so only a directory may nest.
		// A <file> inside a symlink, a fifo or a regular file describes a path
		// that cannot exist, and the archive is refused rather than resolved:
		// dropping such children silently loses members, and keeping them
		// creates a path whose parent is not a directory -- which is exactly
		// the case that let this package's index and its tree walk give two
		// different answers for one path.
		if len(f.Files) > 0 && e.kind != kindDir {
			return fmt.Errorf("%w: %q is of type %q but nests %d member(s)",
				ErrCorrupt, e.path, f.Type, len(f.Files))
		}
		if err := addChildren(e, f.Files, index, lim); err != nil {
			return err
		}
	}
	sort.Slice(parent.children, func(i, j int) bool {
		return parent.children[i].name < parent.children[j].name
	})
	return nil
}

// checkName refuses a <name> that could not be one path component, because such
// a name is how an archive walks out of the directory it is extracted into.
//
// A BACKSLASH IS DELIBERATELY ALLOWED. It is an ordinary character in a POSIX
// filename, so an archive carrying one is not malformed and is not refused
// here. It is a separator on Windows, which makes it a hazard at the point
// where a name becomes a path on a real disk — and that is where
// go-filesystems/unarchive already refuses it, knowing the destination this
// package does not see. Refusing it here would instead make a lawful archive
// unopenable everywhere.
func checkName(name string) error {
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
		return fmt.Errorf("%w: %q is not a usable name", ErrCorrupt, name)
	}
	return nil
}

// checkExtent bounds a member's heap extent against the archive it came from.
func checkExtent(e *entry, heap, size int64) error {
	if e.offset < 0 || e.length < 0 || e.size < 0 {
		return fmt.Errorf("%w: %q has offset %d, length %d, size %d",
			ErrCorrupt, e.path, e.offset, e.length, e.size)
	}
	if e.offset > size-heap || e.length > size-heap-e.offset {
		return fmt.Errorf("%w: %q spans heap bytes %d..%d, past the end of a %d-byte archive",
			ErrCorrupt, e.path, e.offset, e.offset+e.length, size)
	}
	// A stored member's two lengths describe the same bytes, so they must
	// agree. Without this, a stored entry declaring a size larger than its
	// heap extent reads as a file that ends early for no stated reason.
	if stored(e.style) && e.length != e.size {
		return fmt.Errorf("%w: %q is stored but declares length %d and size %d",
			ErrCorrupt, e.path, e.length, e.size)
	}
	// A zlib member cannot decode to more than zlibMaxRatio times its encoded
	// length. Stat reports e.size, and callers size buffers from it, so a lie is
	// refused here instead of being handed on. (bzip2 has no usable bound -- a
	// block of zeros is a million to one -- so its ceiling is ReadFile's.)
	if e.style == encodingZlib && e.size > maxInflate(e.length) {
		return fmt.Errorf("%w: %q is %d zlib bytes and declares %d decoded (at most %d:1)",
			ErrCorrupt, e.path, e.length, e.size, zlibMaxRatio)
	}
	return nil
}

// kindOf maps a <type> string onto what this package does with the entry.
func kindOf(t string) kind {
	switch t {
	case typeDirectory:
		return kindDir
	case typeSymlink:
		return kindSymlink
	case typeFile:
		return kindFile
	default:
		return kindOther
	}
}

// parseMode reads <mode>, WHICH IS OCTAL AND WHOSE LEADING ZERO IS OPTIONAL.
//
// /usr/bin/xar writes <mode>0644</mode> for an ordinary file and
// <mode>4755</mode> for a setuid one. Both are octal. strconv.ParseUint with
// base 0 gets the first right for the wrong reason — it infers octal from the
// leading zero — and the second wrong, reading 4755 as decimal, which is
// 0o11223. Base 8 is stated explicitly here, and the fixture carries a setuid
// member so that no corpus of leading-zero modes can hide the difference.
//
// An absent <mode> yields zero permissions, which is what the archive said.
func parseMode(s string) (uint16, error) {
	if s == "" {
		return 0, nil
	}
	m, err := strconv.ParseUint(s, 8, 32)
	if err != nil {
		return 0, fmt.Errorf("mode %q is not octal: %w", s, err)
	}
	return uint16(m & modePerm), nil
}

// mode is the POSIX st_mode filesystem.Stat carries: the type bits from <type>
// ORed with the permission bits from <mode>.
func (e *entry) mode() uint16 {
	switch e.kind {
	case kindDir:
		return modeDir | e.perm
	case kindSymlink:
		return modeSymlink | e.perm
	case kindOther:
		// XAR's remaining types are fifo, socket and device nodes. None has
		// contents, and a caller that has to tell them apart needs more than a
		// uint16, so they share one marker rather than being guessed at.
		return modeFIFO | e.perm
	default:
		return modeRegular | e.perm
	}
}

// fileType is the DirEntry type byte this organisation's drivers agree on:
// 2 for a directory, 10 (DT_LNK) for a symlink, 0 for everything else.
func (e *entry) fileType() uint8 {
	switch e.kind {
	case kindDir:
		return 2
	case kindSymlink:
		return 10
	default:
		return 0
	}
}
