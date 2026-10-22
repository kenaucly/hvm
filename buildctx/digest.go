package buildctx

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
)

// Digest returns the digest of the build context in the tar stream r, built
// with the Dockerfile at the context path dockerfile, as "sha256:" and 64
// lower-case hex digits. It covers dockerfile and, in stream order, each
// entry's type, cleaned name, permission bits, link target and size and a
// regular file's bytes, so the same tree digests alike whoever packed it and
// whenever; owners and mtimes are ignored. A stream Extract would reject
// fails Digest too.
func Digest(r io.Reader, dockerfile string) (string, error) {
	d := newDigester(dockerfile)
	err := walk(r, func(h *tar.Header, name string, body io.Reader) error {
		d.entry(h, name)
		if h.Typeflag == tar.TypeReg {
			_, err := io.Copy(d.h, body)
			return err
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return d.sum(), nil
}

// ExtractDigest extracts the tar stream r into dir as Extract does and
// returns its Digest with dockerfile, reading the stream once.
func ExtractDigest(r io.Reader, dir string, maxBytes int64, dockerfile string) (string, error) {
	x, err := newExtractor(dir, maxBytes)
	if err != nil {
		return "", err
	}
	defer x.root.Close()
	d := newDigester(dockerfile)
	err = walk(r, func(h *tar.Header, name string, body io.Reader) error {
		d.entry(h, name)
		if h.Typeflag == tar.TypeReg {
			body = io.TeeReader(body, d.h)
		}
		return x.visit(h, name, body)
	})
	if err != nil {
		return "", err
	}
	return d.sum(), nil
}

// digester hashes a build context: dockerfile\x00<name>\n first, then for
// each entry <type>\x00<name>\x00<mode>\x00<linkname>\x00<size>\n followed
// by a regular file's bytes, which the caller writes to h.
type digester struct {
	h hash.Hash
}

func newDigester(dockerfile string) *digester {
	d := &digester{h: sha256.New()}
	fmt.Fprintf(d.h, "dockerfile\x00%s\n", dockerfile)
	return d
}

// entry hashes the header line of one entry walk let through.
func (d *digester) entry(h *tar.Header, name string) {
	typ, link := "f", ""
	switch h.Typeflag {
	case tar.TypeDir:
		typ = "d"
	case tar.TypeSymlink:
		typ, link = "l", h.Linkname
	}
	fmt.Fprintf(d.h, "%s\x00%s\x00%o\x00%s\x00%d\n", typ, name, h.Mode&0o777, link, h.Size)
}

func (d *digester) sum() string {
	return "sha256:" + hex.EncodeToString(d.h.Sum(nil))
}
