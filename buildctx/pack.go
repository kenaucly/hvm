package buildctx

import (
	"archive/tar"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Pack writes the build context at contextDir to w as a tar stream, leaving
// out what .dockerignore excludes (the .dockerignore file itself is always
// included). Directories, regular files and symlinks (target verbatim) are
// written with their permission bits; sockets, devices and fifos are skipped.
// An ignored directory is skipped whole unless some pattern starts with "!",
// in which case each of its children is judged on its own. exclude holds
// context-relative slash paths left out whatever .dockerignore says; the CLI
// names the secrets file there so it never leaves the laptop.
func Pack(contextDir string, w io.Writer, exclude ...string) error {
	patterns, err := ReadIgnore(contextDir)
	if err != nil {
		return fmt.Errorf("buildctx: %w", err)
	}
	negated := false
	for _, p := range patterns {
		if strings.HasPrefix(p, "!") {
			negated = true
		}
	}
	tw := tar.NewWriter(w)
	err = filepath.WalkDir(contextDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relOS, err := filepath.Rel(contextDir, p)
		if err != nil {
			return err
		}
		if relOS == "." {
			return nil
		}
		rel := filepath.ToSlash(relOS)
		if slices.Contains(exclude, rel) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if rel != ".dockerignore" && Ignored(patterns, rel) {
			if d.IsDir() && !negated {
				return fs.SkipDir
			}
			return nil
		}
		return packEntry(tw, p, rel, d)
	})
	if err != nil {
		return fmt.Errorf("buildctx: %w", err)
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("buildctx: %w", err)
	}
	return nil
}

// packEntry writes the file at p to tw under the name rel.
func packEntry(tw *tar.Writer, p, rel string, d fs.DirEntry) error {
	info, err := d.Info()
	if err != nil {
		return err
	}
	h := &tar.Header{
		Name:    rel,
		Mode:    int64(info.Mode().Perm()),
		ModTime: info.ModTime(),
	}
	switch t := info.Mode().Type(); {
	case t == 0:
		h.Typeflag = tar.TypeReg
		h.Size = info.Size()
	case t&fs.ModeDir != 0:
		h.Typeflag = tar.TypeDir
	case t&fs.ModeSymlink != 0:
		h.Typeflag = tar.TypeSymlink
		if h.Linkname, err = os.Readlink(p); err != nil {
			return err
		}
	default:
		return nil // sockets, devices, fifos
	}
	if err := tw.WriteHeader(h); err != nil {
		return err
	}
	if h.Typeflag != tar.TypeReg {
		return nil
	}
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(tw, f)
	return err
}
