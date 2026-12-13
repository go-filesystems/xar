// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package xar

import (
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func hexOf(sum []byte) string { return hex.EncodeToString(sum) }

// summed builds an archive with one stored member "a" holding body, declared
// with the given archived and extracted checksum elements.
func summed(body, archived, extracted string) *crafted {
	toc := fmt.Sprintf(`<xar><toc><file id="1"><data><length>%d</length><offset>0</offset><size>%d</size>`+
		`<encoding style="%s"/>%s%s</data><mode>0644</mode><type>file</type><name>a</name></file></toc></xar>`,
		len(body), len(body), encodingStored, archived, extracted)
	return &crafted{toc: toc, heap: []byte(body)}
}

func sumElem(tag, style, hexs string) string {
	return fmt.Sprintf(`<%s style="%s">%s</%s>`, tag, style, hexs, tag)
}

func TestChecksumVerified(t *testing.T) {
	const body = "payload"
	s1 := sha1.Sum([]byte(body))
	s256 := sha256.Sum256([]byte(body))
	s512 := sha512.Sum512([]byte(body))
	m5 := md5.Sum([]byte(body))
	good := map[string]string{
		"sha1": hexOf(s1[:]), "sha256": hexOf(s256[:]), "sha512": hexOf(s512[:]), "md5": hexOf(m5[:]),
	}
	for style, h := range good {
		f, err := summed(body, sumElem("archived-checksum", style, h), sumElem("extracted-checksum", style, h)).open()
		if err != nil {
			t.Fatal(err)
		}
		got, err := f.ReadFile("/a")
		if err != nil || string(got) != body {
			t.Errorf("%s: ReadFile = %q, %v", style, got, err)
		}
	}
	// "none" and absent mean the archive declared nothing.
	for _, c := range []*crafted{
		summed(body, sumElem("archived-checksum", "none", ""), sumElem("extracted-checksum", "none", "")),
		summed(body, "", ""),
	} {
		f, err := c.open()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.ReadFile("/a"); err != nil {
			t.Errorf("undeclared checksum refused: %v", err)
		}
	}
}

func TestChecksumMismatchRefused(t *testing.T) {
	const body = "payload"
	s := sha1.Sum([]byte(body))
	good := hexOf(s[:])
	bad := strings.Repeat("00", len(s))
	for name, c := range map[string]*crafted{
		"extracted":        summed(body, "", sumElem("extracted-checksum", "sha1", bad)),
		"archived":         summed(body, sumElem("archived-checksum", "sha1", bad), ""),
		"extracted-nonhex": summed(body, "", sumElem("extracted-checksum", "sha1", "zz")),
		"archived-only-ok-extracted-bad": summed(body,
			sumElem("archived-checksum", "sha1", good), sumElem("extracted-checksum", "sha1", bad)),
	} {
		f, err := c.open()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		_, err = f.ReadFile("/a")
		if !errors.Is(err, ErrChecksum) || !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: ReadFile = %v, want ErrChecksum", name, err)
		}
	}
}

func TestChecksumUnknownStyleRefused(t *testing.T) {
	f, err := summed("x", "", sumElem("extracted-checksum", "sha3-999", "00")).open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.ReadFile("/a"); !errors.Is(err, ErrUnsupportedEncoding) {
		t.Errorf("ReadFile = %v, want ErrUnsupportedEncoding", err)
	}
	f, err = summed("x", sumElem("archived-checksum", "sha3-999", "00"), "").open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.ReadFile("/a"); !errors.Is(err, ErrUnsupportedEncoding) {
		t.Errorf("archived: ReadFile = %v, want ErrUnsupportedEncoding", err)
	}
}

// A compressed member is verified on its decoded bytes AND its heap bytes.
func TestChecksumCompressedMember(t *testing.T) {
	z := zlibBytes([]byte("hello\n"))
	es := sha1.Sum([]byte("hello\n"))
	as := sha1.Sum(z)
	mk := func(a, e string) *crafted {
		toc := fmt.Sprintf(`<xar><toc><file id="1"><data><length>%d</length><offset>0</offset><size>6</size>`+
			`<encoding style="%s"/>%s%s</data><type>file</type><name>a</name></file></toc></xar>`,
			len(z), encodingZlib, sumElem("archived-checksum", "sha1", a), sumElem("extracted-checksum", "sha1", e))
		return &crafted{toc: toc, heap: z}
	}
	f, err := mk(hexOf(as[:]), hexOf(es[:])).open()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := f.ReadFile("/a"); err != nil || string(got) != "hello\n" {
		t.Fatalf("ReadFile = %q, %v", got, err)
	}
	f, err = mk(hexOf(as[:]), hexOf(as[:])).open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.ReadFile("/a"); !errors.Is(err, ErrChecksum) {
		t.Errorf("wrong extracted digest: %v", err)
	}
}

func TestHardLinkResolved(t *testing.T) {
	toc := `<xar><toc>` +
		`<file id="1"><data><length>5</length><offset>0</offset><size>5</size><encoding style="application/octet-stream"/></data>` +
		`<type link="original">hardlink</type><name>a</name></file>` +
		`<file id="3"><type>hardlink</type><name>c</name></file>` +
		`<file id="2"><type link="1">hardlink</type><name>b</name></file>` +
		`</toc></xar>`
	f, err := (&crafted{toc: toc, heap: []byte("hello")}).open()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/a", "/b"} {
		got, err := f.ReadFile(p)
		if err != nil || string(got) != "hello" {
			t.Errorf("ReadFile(%s) = %q, %v", p, got, err)
		}
	}
	// A member with no link attribute is skipped by the reference xar; it is
	// not a file here and does not stop the archive from opening.
	if got, err := f.ReadFile("/c"); err == nil {
		t.Errorf("ReadFile(/c) = %q, want an error", got)
	}
	st := statOf(t, f, "/b")
	if st.Size() != 5 {
		t.Errorf("hard link size = %d, want 5", st.Size())
	}
}

func TestHardLinkRefusals(t *testing.T) {
	file := `<file id="1"><data><length>1</length><offset>0</offset><size>1</size></data><type>file</type><name>a</name></file>`
	for name, link := range map[string]string{
		"missing target": `<file id="2"><type link="9">hardlink</type><name>b</name></file>`,
		"bad id":         `<file id="2"><type link="x">hardlink</type><name>b</name></file>`,
		"link to link": `<file id="2"><type link="3">hardlink</type><name>b</name></file>` +
			`<file id="3"><type link="2">hardlink</type><name>c</name></file>`,
	} {
		_, err := (&crafted{toc: `<xar><toc>` + file + link + `</toc></xar>`, heap: []byte("x")}).open()
		if !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: open = %v, want ErrCorrupt", name, err)
		}
	}
}

// FuzzChecksum mutates the checksum elements and the member bytes together.
func FuzzChecksum(f *testing.F) {
	s := sha1.Sum([]byte("payload"))
	f.Add("sha1", hexOf(s[:]), []byte("payload"))
	f.Add("md5", "", []byte(nil))
	f.Add("none", "zz", []byte("x"))
	f.Fuzz(func(t *testing.T, style, h string, body []byte) {
		if strings.ContainsAny(style+h, "<>&\"") {
			return
		}
		c := summed(string(body), sumElem("archived-checksum", style, h), sumElem("extracted-checksum", style, h))
		f, err := c.open()
		if err != nil {
			return
		}
		_, _ = f.ReadFile("/a")
	})
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("boom") }

func TestVerifyDigestReadError(t *testing.T) {
	err := verifyDigest("/a", "archived", xmlChecksum{Style: "sha1"}, failingReader{})
	if !errors.Is(err, ErrCorrupt) {
		t.Errorf("verifyDigest = %v, want ErrCorrupt", err)
	}
}

func TestVerifyDigestMessages(t *testing.T) {
	err := verifyDigest("/a", "archived", xmlChecksum{Style: "sha1"}, failingReader{})
	if errors.Is(err, ErrChecksum) || !strings.Contains(err.Error(), "hashing for the archived checksum") || !strings.Contains(err.Error(), "boom") {
		t.Errorf("read failure reported as %v", err)
	}
	// An archive that declares no digest is accepted without reading anything.
	for _, style := range []string{"", "none"} {
		if err := verifyDigest("/a", "archived", xmlChecksum{Style: style}, failingReader{}); err != nil {
			t.Errorf("style %q: verifyDigest = %v, want nil", style, err)
		}
	}
}

func TestHardLinkRefusalMessages(t *testing.T) {
	file := `<file id="1"><data><length>1</length><offset>0</offset><size>1</size></data><type>file</type><name>a</name></file>`
	for want, link := range map[string]string{
		`is a hard link with link "x"`:                `<file id="2"><type link="x">hardlink</type><name>b</name></file>`,
		`is a hard link to id 9, which is not a file`: `<file id="2"><type link="9">hardlink</type><name>b</name></file>`,
	} {
		_, err := (&crafted{toc: `<xar><toc>` + file + link + `</toc></xar>`, heap: []byte("x")}).open()
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), `"/b"`) {
			t.Errorf("open = %v, want a message containing %q", err, want)
		}
	}
}
