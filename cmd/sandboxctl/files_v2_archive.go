package main

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

type fileV2ContextReader struct {
	context.Context
	io.Reader
}

func (r fileV2ContextReader) Read(p []byte) (int, error) {
	if err := r.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func (c *client) fileV2Upload(cmd *cobra.Command, m machine, caps fileV2Capabilities, local, remote, overwrite string, recursive, follow bool) error {
	info, err := os.Lstat(local)
	if err != nil {
		return err
	}
	var source *os.File
	var target, route string
	options := map[string]string{"overwrite": overwrite}
	switch {
	case info.IsDir():
		if !recursive {
			return errors.New("use --recursive to copy directories")
		}
		if follow {
			return errors.New("--follow-target applies to regular file uploads")
		}
		route = "archive"
		target, err = caps.target(remote)
		if err != nil {
			return err
		}
		var entry fileV2Entry
		if err = c.get(cmd.Context(), fileV2Query(filesV2Base(m.ID), "stat", target, nil), &entry); err != nil {
			return err
		}
		if entry.Type != "directory" {
			return errors.New("the Guest archive destination must be an existing directory")
		}
		source, err = fileV2BuildTar(cmd.Context(), local, caps.MaxArchiveEntries, caps.MaxUploadBytes)
		if err == nil {
			defer os.Remove(source.Name())
		}
	case info.Mode().IsRegular():
		route = "write"
		options["follow"] = strconv.FormatBool(follow)
		target, err = c.fileV2CopyTarget(cmd.Context(), m.ID, caps, remote, filepath.Base(local))
		if err != nil {
			return err
		}
		source, err = os.Open(local)
	default:
		return fmt.Errorf("cannot upload local file type %s as a single file", info.Mode().Type())
	}
	if err != nil {
		return err
	}
	defer source.Close()
	info, err = source.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	if !info.Mode().IsRegular() || (caps.MaxUploadBytes > 0 && size > caps.MaxUploadBytes) {
		return fmt.Errorf("upload size %d or file type exceeds Guest limits", size)
	}
	if _, err = source.Seek(0, io.SeekStart); err != nil {
		return err
	}
	hasher := sha256.New()
	copied, err := io.Copy(hasher, fileV2ContextReader{cmd.Context(), source})
	if err != nil {
		return err
	}
	if copied != size {
		return errors.New("the upload source changed while it was being prepared")
	}
	if _, err = source.Seek(0, io.SeekStart); err != nil {
		return err
	}
	contentType := "application/octet-stream"
	if route == "archive" {
		contentType = "application/x-tar"
	}
	return c.fileV2Mutate(cmd, m, http.MethodPut, fileV2Query(filesV2Base(m.ID), route, target, options),
		source, http.Header{"Content-Type": {contentType}, "Content-Length": {strconv.FormatInt(size, 10)},
			"X-File-Size": {strconv.FormatInt(size, 10)}, "X-Content-Sha256": {hex.EncodeToString(hasher.Sum(nil))}})
}

type fileV2Inode struct{ device, number uint64 }

type boundedFileArchive struct {
	io.Writer
	remaining int64
}

func (w *boundedFileArchive) Write(p []byte) (int, error) {
	if int64(len(p)) > w.remaining {
		return 0, errors.New("directory archive exceeds the Guest upload limit")
	}
	n, err := w.Writer.Write(p)
	w.remaining -= int64(n)
	return n, err
}

func fileV2BuildTar(ctx context.Context, local string, entryLimit int, byteLimit int64) (*os.File, error) {
	if entryLimit <= 0 {
		entryLimit = 16384
	}
	if byteLimit <= 0 {
		byteLimit = 4 << 30
	}
	local, err := filepath.Abs(local)
	if err != nil {
		return nil, err
	}
	if local == filepath.Dir(local) {
		return nil, errors.New("choose a directory with a basename to archive")
	}
	f, err := os.CreateTemp("", "sandboxctl-files-*.tar")
	if err != nil {
		return nil, err
	}
	writer := tar.NewWriter(&boundedFileArchive{Writer: f, remaining: byteLimit})
	seen := 0
	links := map[string]string{}
	hardlinks := map[fileV2Inode]string{}
	walkErr := filepath.WalkDir(local, func(current string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		seen++
		if seen > entryLimit {
			return errors.New("directory archive exceeds the Guest entry limit")
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		name, err := filepath.Rel(filepath.Dir(local), current)
		if err != nil {
			return err
		}
		name = filepath.ToSlash(name)
		link := ""
		switch {
		case info.IsDir(), info.Mode().IsRegular():
		case info.Mode()&os.ModeSymlink != 0:
			link, err = os.Readlink(current)
			if err != nil {
				return err
			}
			link = filepath.ToSlash(link)
			links[name] = link
		default:
			return fmt.Errorf("archive member %q has unsupported type %s", name, info.Mode().Type())
		}
		header, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		header.Name, header.Format = name, tar.FormatGNU
		if info.Mode().IsRegular() {
			if identity, linked := fileV2Hardlink(info); linked {
				if first, found := hardlinks[identity]; found {
					header.Typeflag, header.Linkname, header.Size = tar.TypeLink, first, 0
				} else {
					hardlinks[identity] = name
				}
			}
		}
		if err := writer.WriteHeader(header); err != nil {
			return err
		}
		if header.Typeflag != tar.TypeReg {
			return nil
		}
		in, err := os.Open(current)
		if err != nil {
			return err
		}
		defer in.Close()
		opened, err := in.Stat()
		if err != nil {
			return err
		}
		if !os.SameFile(opened, info) || !opened.Mode().IsRegular() {
			return fmt.Errorf("archive member %q changed while being opened", name)
		}
		_, err = io.CopyN(writer, fileV2ContextReader{ctx, in}, info.Size())
		return err
	})
	if err := errors.Join(walkErr, writer.Close(), fileV2ValidateLinks(filepath.Base(local), links)); err != nil {
		f.Close()
		os.Remove(f.Name())
		return nil, err
	}
	return f, nil
}

func (c *client) fileV2Download(cmd *cobra.Command, id, remote, local, overwrite string, recursive bool) error {
	var entry fileV2Entry
	base := filesV2Base(id)
	if err := c.get(cmd.Context(), fileV2Query(base, "stat", remote, nil), &entry); err != nil {
		return err
	}
	if entry.Type == "directory" {
		if !recursive {
			return errors.New("use --recursive to copy directories")
		}
		if remote == "/" {
			return errors.New("choose a named Guest directory to copy")
		}
		return c.fileV2DownloadArchive(cmd, fileV2Query(base, "archive", remote, nil), local, path.Base(remote), overwrite == "replace")
	}
	if info, err := os.Stat(local); err == nil && info.IsDir() {
		local = filepath.Join(local, path.Base(remote))
	}
	return c.fileV2Read(cmd, fileV2Query(base, "read", remote, nil), local, overwrite == "replace")
}

func (c *client) fileV2Read(cmd *cobra.Command, endpoint, output string, replace bool) error {
	response, err := c.request(cmd.Context(), http.MethodGet, endpoint, nil, nil)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if output == "-" {
		return fileV2VerifyDownload(response, func(source io.Reader) error {
			_, err := io.Copy(cmd.OutOrStdout(), source)
			return err
		})
	}
	f, err := os.CreateTemp(filepath.Dir(output), ".sandboxctl-file-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	copyErr := fileV2VerifyDownload(response, func(source io.Reader) error {
		_, err := io.Copy(f, source)
		return err
	})
	if err := errors.Join(copyErr, f.Close()); err != nil {
		return err
	}
	if replace {
		return os.Rename(f.Name(), output)
	}
	return os.Link(f.Name(), output)
}

func (c *client) fileV2DownloadArchive(cmd *cobra.Command, endpoint, output, basename string, replace bool) error {
	if output == "-" {
		return errors.New("select an output directory for recursive download")
	}
	if info, err := os.Stat(output); err == nil && info.IsDir() {
		output = filepath.Join(output, basename)
	}
	stage, err := os.MkdirTemp(filepath.Dir(output), ".sandboxctl-tree-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	response, err := c.request(cmd.Context(), http.MethodGet, endpoint, nil, nil)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if err := fileV2VerifyDownload(response, func(source io.Reader) error {
		return fileV2ExtractTar(source, stage, basename)
	}); err != nil {
		return err
	}
	incoming := filepath.Join(stage, basename)
	return publishFilesV2Directory(incoming, output, replace)
}

func fileV2VerifyDownload(response *http.Response, consume func(io.Reader) error) error {
	hash := sha256.New()
	source := io.TeeReader(response.Body, hash)
	if err := consume(source); err != nil {
		return err
	}
	// A tar reader can finish before the HTTP stream publishes its trailer.
	if _, err := io.Copy(io.Discard, source); err != nil {
		return err
	}
	expected := response.Trailer.Get("X-Content-SHA256")
	if expected == "" {
		expected = response.Header.Get("X-Content-SHA256")
	}
	if expected == "" || hex.EncodeToString(hash.Sum(nil)) != expected {
		return errors.New("the download did not match the Guest SHA-256 receipt")
	}
	return nil
}

func fileV2ArchiveMember(root, name string) bool {
	return filepath.IsLocal(filepath.FromSlash(name)) && path.Clean(name) == name &&
		(name == root || strings.HasPrefix(name, root+"/"))
}

func fileV2ValidateLinks(root string, links map[string]string) error {
	for name, link := range links {
		if link == "" || path.IsAbs(link) || strings.ContainsAny(link, "\x00\\") {
			return fmt.Errorf("archive symlink %q has an invalid target", name)
		}
	}
	for name, link := range links {
		components := strings.Split(path.Dir(name), "/")
		pending := strings.Split(link, "/")
		followed := 0
		for len(pending) != 0 {
			next := pending[0]
			pending = pending[1:]
			switch next {
			case "", ".":
			case "..":
				if len(components) < 2 {
					return fmt.Errorf("archive symlink %q escapes its selected root", name)
				}
				components = components[:len(components)-1]
			default:
				components = append(components, next)
				if nested, found := links[strings.Join(components, "/")]; found {
					followed++
					if followed > 40 {
						return fmt.Errorf("archive symlink %q has too many nested targets", name)
					}
					components = components[:len(components)-1]
					pending = append(strings.Split(nested, "/"), pending...)
				}
			}
		}
		if len(components) == 0 || components[0] != root {
			return fmt.Errorf("archive symlink %q escapes its selected root", name)
		}
	}
	return nil
}

func fileV2ExtractTar(source io.Reader, stage, root string) error {
	reader := tar.NewReader(source)
	seen := map[string]byte{}
	symlinks := map[string]string{}
	var hardlinks []*tar.Header
	var directories []*tar.Header
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimSuffix(header.Name, "/")
		if !fileV2ArchiveMember(root, name) || len(seen) >= 16384 || seen[name] != 0 {
			return fmt.Errorf("invalid or duplicate archive member %q", header.Name)
		}
		if name != root && seen[path.Dir(name)] != tar.TypeDir {
			return fmt.Errorf("archive member %q has no directory parent", name)
		}
		header.Name = name
		target := filepath.Join(stage, filepath.FromSlash(name))
		mode := fs.FileMode(header.Mode) & fs.ModePerm
		seen[name] = header.Typeflag
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.Mkdir(target, 0700); err != nil {
				return err
			}
			directories = append(directories, header)
		case tar.TypeReg:
			f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, reader)
			if err := errors.Join(err, f.Close()); err != nil {
				return err
			}
		case tar.TypeSymlink:
			symlinks[name] = header.Linkname
		case tar.TypeLink:
			if !fileV2ArchiveMember(root, header.Linkname) {
				return fmt.Errorf("archive hardlink %q escapes its selected root", name)
			}
			hardlinks = append(hardlinks, header)
		default:
			return fmt.Errorf("archive member %q has unsupported type %d", name, header.Typeflag)
		}
	}
	if seen[root] != tar.TypeDir {
		return errors.New("directory archive has no matching root")
	}
	for _, header := range hardlinks {
		if seen[header.Linkname] != tar.TypeReg {
			return fmt.Errorf("hardlink %q does not target an archived regular file", header.Name)
		}
		if err := os.Link(filepath.Join(stage, filepath.FromSlash(header.Linkname)), filepath.Join(stage, filepath.FromSlash(header.Name))); err != nil {
			return err
		}
	}
	if err := fileV2ValidateLinks(root, symlinks); err != nil {
		return err
	}
	for name, link := range symlinks {
		if err := os.Symlink(filepath.FromSlash(link), filepath.Join(stage, filepath.FromSlash(name))); err != nil {
			return err
		}
	}
	for i := len(directories) - 1; i >= 0; i-- {
		header := directories[i]
		if err := os.Chmod(filepath.Join(stage, filepath.FromSlash(header.Name)), fs.FileMode(header.Mode)&fs.ModePerm); err != nil {
			return err
		}
	}
	return nil
}
