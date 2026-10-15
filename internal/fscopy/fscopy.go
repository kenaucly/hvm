// Package fscopy copies files, as reflinks where the filesystem shares
// extents and otherwise keeping holes.
package fscopy

import (
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// seekData is f.Seek(off, SEEK_DATA), a variable so that tests can take the
// fallback for a filesystem without SEEK_DATA.
var seekData = func(f *os.File, off int64) (int64, error) {
	return f.Seek(off, unix.SEEK_DATA)
}

// CopySparse copies src, read from offset 0, into dst, written from offset 0,
// leaving the holes of src as holes in dst: it walks the data extents with
// SEEK_DATA and SEEK_HOLE, copies each at its own offset and truncates dst to
// the length of src, so that a trailing hole keeps the length. On a
// filesystem without SEEK_DATA it copies everything once with io.Copy.
func CopySparse(dst, src *os.File) error {
	info, err := src.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	for off := int64(0); off < size; {
		data, err := seekData(src, off)
		if errors.Is(err, unix.ENXIO) {
			break
		}
		if off == 0 && (errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOTSUP)) {
			if _, err := src.Seek(0, io.SeekStart); err != nil {
				return err
			}
			_, err := io.Copy(dst, src)
			return err
		}
		if err != nil {
			return err
		}
		hole, err := src.Seek(data, unix.SEEK_HOLE)
		if err != nil {
			return err
		}
		hole = min(hole, size)
		if hole <= data {
			break
		}
		if _, err := src.Seek(data, io.SeekStart); err != nil {
			return err
		}
		if _, err := dst.Seek(data, io.SeekStart); err != nil {
			return err
		}
		if _, err := io.CopyN(dst, src, hole-data); err != nil {
			return err
		}
		off = hole
	}
	return dst.Truncate(size)
}
