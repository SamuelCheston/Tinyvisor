package main

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const (
	manifestLimit  = 1 << 20
	bundleLimit    = int64(16 << 30)
	unpackedLimit  = uint64(32 << 30)
	entryLimit     = 100000
	bundleManifest = "instance.json"
	bundlePayload  = "workdir.zip"
)

type importArchive struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256,omitempty"`
}

type importManifest struct {
	Version   int            `json:"version"`
	ImportID  string         `json:"importId"`
	Instance  ScriptPayload  `json:"instance"`
	Directory string         `json:"directory"`
	Archive   *importArchive `json:"archive,omitempty"`
}

func readMigrationJSON(r io.Reader, value any) error {
	data, err := io.ReadAll(io.LimitReader(r, manifestLimit+1))
	if err != nil {
		return err
	}
	if len(data) > manifestLimit {
		return errors.New("migration metadata exceeds size limit")
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("expected a single JSON object")
	}
	return nil
}

func atomicMigrationFile(name string, mode fs.FileMode, write func(*os.File) error) error {
	temp, err := os.CreateTemp(filepath.Dir(name), ".tinyvisor-write-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	defer temp.Close()
	if err := temp.Chmod(mode); err != nil {
		return err
	}
	if err := write(temp); err != nil {
		return err
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(temp.Name(), name)
}

func writeMigrationJSON(name string, value any, mode fs.FileMode) error {
	return atomicMigrationFile(name, mode, func(file *os.File) error {
		encoder := json.NewEncoder(file)
		encoder.SetIndent("", "  ")
		return encoder.Encode(value)
	})
}

func copyBounded(w io.Writer, r io.Reader, limit int64) error {
	n, err := io.Copy(w, io.LimitReader(r, limit+1))
	if err != nil {
		return err
	}
	if n > limit {
		return errors.New("migration content exceeds size limit")
	}
	return nil
}

func digestFile(name string) (string, error) {
	file, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if err := copyBounded(hash, file, bundleLimit); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func migrationEntryName(name string) bool {
	return name != "." && fs.ValidPath(name) && !strings.ContainsAny(name, "\\:\x00")
}

func localLink(entry, target string) bool {
	resolved := path.Clean(path.Join(path.Dir(entry), target))
	return target != "" && !path.IsAbs(target) && !strings.ContainsAny(target, "\\:\x00") &&
		(resolved == "." || migrationEntryName(resolved))
}

func validateMigrationLinks(root string, links []string) error {
	for _, name := range links {
		resolved, err := filepath.EvalSymlinks(filepath.Join(root, filepath.FromSlash(name)))
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		relative, err := filepath.Rel(root, resolved)
		if err != nil || !filepath.IsLocal(relative) {
			return fmt.Errorf("%s: symbolic link leaves working directory", name)
		}
	}
	return nil
}

func extractMigrationZIP(filename, destination string) error {
	reader, err := zip.OpenReader(filename)
	if err != nil {
		return err
	}
	defer reader.Close()
	if len(reader.File) > entryLimit {
		return errors.New("too many archive entries")
	}
	if err := os.Mkdir(destination, 0700); err != nil {
		return err
	}
	root, err := os.OpenRoot(destination)
	if err != nil {
		return err
	}
	defer root.Close()

	seen := make(map[string]bool)
	var links []*zip.File
	var linkNames []string
	var directories []*zip.File
	var total uint64
	for _, item := range reader.File {
		name := strings.TrimSuffix(item.Name, "/")
		if !migrationEntryName(name) || seen[name] {
			return fmt.Errorf("invalid or duplicate archive path %q", item.Name)
		}
		seen[name] = true
		if item.UncompressedSize64 > unpackedLimit-total {
			return errors.New("archive exceeds expanded size limit")
		}
		total += item.UncompressedSize64
		mode := item.Mode()
		switch {
		case mode.IsDir():
			if err := root.MkdirAll(name, 0700); err != nil {
				return err
			}
			directories = append(directories, item)
		case mode&os.ModeSymlink != 0:
			if item.UncompressedSize64 > 4096 {
				return fmt.Errorf("%s: symbolic link is too long", name)
			}
			links = append(links, item)
			linkNames = append(linkNames, name)
		case mode.IsRegular():
			if err := root.MkdirAll(path.Dir(name), 0700); err != nil {
				return err
			}
			if err := extractMigrationFile(root, name, item); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		default:
			return fmt.Errorf("%s: unsupported archive entry type", name)
		}
	}
	for _, item := range links {
		if err := extractMigrationLink(root, item); err != nil {
			return err
		}
	}
	if err := validateMigrationLinks(destination, linkNames); err != nil {
		return err
	}
	for _, item := range directories {
		// Keep staging directories traversable until the directory is installed.
		if err := root.Chmod(strings.TrimSuffix(item.Name, "/"), item.Mode().Perm()|0700); err != nil {
			return err
		}
	}
	return nil
}

func extractMigrationFile(root *os.Root, name string, item *zip.File) error {
	in, err := item.Open()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer out.Close()
	if err := copyBounded(out, in, int64(item.UncompressedSize64)); err != nil {
		return err
	}
	mode := item.Mode().Perm()
	// ZIPs produced without Unix mode metadata use a usable regular-file mode.
	if mode == 0 {
		mode = 0644
	}
	if err := out.Chmod(mode); err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		return err
	}
	return out.Close()
}

func extractMigrationLink(root *os.Root, item *zip.File) error {
	in, err := item.Open()
	if err != nil {
		return err
	}
	defer in.Close()
	target, err := io.ReadAll(io.LimitReader(in, 4097))
	if err != nil {
		return err
	}
	if len(target) > 4096 || !localLink(item.Name, string(target)) {
		return fmt.Errorf("%s: invalid symbolic link target", item.Name)
	}
	if err := root.MkdirAll(path.Dir(item.Name), 0700); err != nil {
		return err
	}
	if err := checkMigrationParents(root, item.Name); err != nil {
		return err
	}
	return root.Symlink(string(target), item.Name)
}

func writeWorkDirZIP(w io.Writer, directory string) error {
	root, err := filepath.EvalSymlinks(directory)
	if err != nil {
		return err
	}
	writer := zip.NewWriter(w)
	var links []string
	var total uint64
	var count int
	err = filepath.WalkDir(root, func(filename string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if filename == root {
			return nil
		}
		count++
		if count > entryLimit {
			return errors.New("too many working directory entries")
		}
		name, err := filepath.Rel(root, filename)
		if err != nil {
			return err
		}
		name = filepath.ToSlash(name)
		if !migrationEntryName(name) {
			return fmt.Errorf("unsupported export path %q", name)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		mode := info.Mode()
		if !mode.IsRegular() && !mode.IsDir() && mode&os.ModeSymlink == 0 {
			return fmt.Errorf("%s: unsupported file type", name)
		}
		header, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		header.Name = name
		header.Method = zip.Deflate
		if mode.IsDir() {
			header.Name += "/"
			header.Method = zip.Store
		}
		out, err := writer.CreateHeader(header)
		if err != nil {
			return err
		}
		if mode.IsDir() {
			return nil
		}
		if mode&os.ModeSymlink != 0 {
			target, err := os.Readlink(filename)
			if err != nil {
				return err
			}
			if uint64(len(target)) > unpackedLimit-total || len(target) > 4096 || !localLink(name, target) {
				return fmt.Errorf("%s: symbolic link leaves working directory or exceeds size limit", name)
			}
			total += uint64(len(target))
			links = append(links, name)
			_, err = io.WriteString(out, target)
			return err
		}
		if uint64(info.Size()) > unpackedLimit-total {
			return errors.New("working directory exceeds size limit")
		}
		total += uint64(info.Size())
		return archiveRegularFile(out, filename, info)
	})
	if err != nil {
		return err
	}
	if err := validateMigrationLinks(root, links); err != nil {
		return err
	}
	return writer.Close()
}

func archiveRegularFile(out io.Writer, filename string, before fs.FileInfo) error {
	file, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer file.Close()
	current, err := file.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(before, current) {
		return fmt.Errorf("%s: file changed during export", filename)
	}
	if err := copyBounded(out, file, before.Size()); err != nil {
		return fmt.Errorf("%s: %w", filename, err)
	}
	after, err := os.Lstat(filename)
	if err != nil {
		return err
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || before.ModTime() != after.ModTime() {
		return fmt.Errorf("%s: file changed during export", filename)
	}
	return nil
}
