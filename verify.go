// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package xar

import (
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"strings"
)

// newHash maps a checksum style to its hash; known is false for a style this
// package cannot compute.
func newHash(style string) (h hash.Hash, known bool) {
	switch strings.ToLower(strings.TrimSpace(style)) {
	case "sha1":
		return sha1.New(), true
	case "sha256":
		return sha256.New(), true
	case "sha512":
		return sha512.New(), true
	case "md5":
		return md5.New(), true
	}
	// A usable hash even when unknown, so that a caller that forgot to test
	// known fails by its value (a digest mismatch) and not by a nil dereference.
	return sha256.New(), false
}

// declaresNothing reports the styles that mean the archive declared no digest.
func declaresNothing(style string) bool {
	switch strings.ToLower(strings.TrimSpace(style)) {
	case "", "none":
		return true
	}
	return false
}

// verifyDigest compares the digest of r with the one an archive declared. An
// archive that declares nothing (no style, or "none") is accepted: the digests
// are not authenticated, so whoever can edit the archive can drop them anyway.
// One that declares a digest this package cannot compute is refused rather than
// silently skipped.
func verifyDigest(path, what string, c xmlChecksum, r io.Reader) error {
	if declaresNothing(c.Style) {
		return nil
	}
	h, known := newHash(c.Style)
	if !known {
		return fmt.Errorf("%w: %q declares a %s checksum of unknown style %q",
			ErrUnsupportedEncoding, path, what, c.Style)
	}
	if _, err := io.Copy(h, r); err != nil {
		return fmt.Errorf("%w: %s: hashing for the %s checksum: %w", ErrCorrupt, path, what, err)
	}
	want, err := hex.DecodeString(strings.TrimSpace(c.Hex))
	if err != nil || !bytes.Equal(want, h.Sum(nil)) {
		return fmt.Errorf("%w: %q does not match its %s checksum", ErrChecksum, path, what)
	}
	return nil
}

// verifyMember checks the digests the table of contents declares for e against
// the bytes of the heap (archived) and the decoded contents (extracted). The
// decoded bytes are already in memory when ReadFile calls this; the heap extent
// is streamed, so nothing is allocated for it.
func (f *FS) verifyMember(e *entry, decoded []byte) error {
	raw := io.NewSectionReader(f.r, f.heap+e.offset, e.length)
	if err := verifyDigest(e.path, "archived", e.archived, raw); err != nil {
		return err
	}
	return verifyDigest(e.path, "extracted", e.extracted, bytes.NewReader(decoded))
}
