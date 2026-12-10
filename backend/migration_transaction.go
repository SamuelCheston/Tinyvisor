package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type importConflict struct {
	Kind        string `json:"kind"`
	Path        string `json:"path,omitempty"`
	Detail      string `json:"detail,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
}

type importMove struct {
	Path    string `json:"path"`
	Existed bool   `json:"existed"`
}

type importJournal struct {
	Target       string       `json:"target"`
	Stage        string       `json:"stage"`
	Moves        []importMove `json:"moves"`
	NewDirectory bool         `json:"newDirectory"`
}

func pathInfo(name string) (fs.FileInfo, error) {
	info, err := os.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return info, err
}

func entryFingerprint(filename string, info fs.FileInfo) (string, error) {
	switch {
	case info.Mode().IsRegular():
		digest, err := digestFile(filename)
		return fmt.Sprintf("%o:%s", info.Mode().Perm(), digest), err
	case info.Mode()&os.ModeSymlink != 0:
		return os.Readlink(filename)
	case info.IsDir():
		hash := sha256.New()
		err := filepath.WalkDir(filename, func(name string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			relative, err := filepath.Rel(filename, name)
			if err != nil {
				return err
			}
			item, err := entry.Info()
			if err != nil {
				return err
			}
			fmt.Fprintf(hash, "%q:%o\n", relative, item.Mode())
			if !item.IsDir() {
				value, err := entryFingerprint(name, item)
				if err != nil {
					return err
				}
				fmt.Fprintf(hash, "%q\n", value)
			}
			return nil
		})
		return fmt.Sprintf("%x", hash.Sum(nil)), err
	default:
		return "", errors.New("unsupported destination entry type")
	}
}

func planImportMoves(staged, target string, accepted map[string]string) ([]importMove, []importConflict, error) {
	var moves []importMove
	var conflicts []importConflict
	err := filepath.WalkDir(staged, func(filename string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if filename == staged {
			return nil
		}
		relative, err := filepath.Rel(staged, filename)
		if err != nil {
			return err
		}
		dest := filepath.Join(target, relative)
		actual, err := pathInfo(dest)
		if err != nil {
			return err
		}
		if actual == nil {
			moves = append(moves, importMove{Path: relative})
		} else {
			if actual.IsDir() && entry.IsDir() {
				return nil
			}
			proposed, err := entry.Info()
			if err != nil {
				return err
			}
			oldValue, err := entryFingerprint(dest, actual)
			if err != nil {
				return fmt.Errorf("%s: %w", relative, err)
			}
			if actual.Mode().Type() == proposed.Mode().Type() {
				newValue, err := entryFingerprint(filename, proposed)
				if err != nil {
					return err
				}
				if oldValue == newValue && actual.Mode().Perm() == proposed.Mode().Perm() {
					return nil
				}
			}
			conflicts = append(conflicts, importConflict{
				Kind: "file", Path: filepath.ToSlash(relative),
				Detail: "archive and destination entries differ", Fingerprint: fmt.Sprintf("%o:%s", actual.Mode(), oldValue),
			})
			if accepted[filepath.ToSlash(relative)] == "overwrite" {
				moves = append(moves, importMove{Path: relative, Existed: true})
			}
		}
		if entry.IsDir() {
			return filepath.SkipDir
		}
		return nil
	})
	return moves, conflicts, err
}

func (j importJournal) apply() error {
	content := filepath.Join(j.Stage, "content")
	if j.NewDirectory {
		if info, err := pathInfo(j.Target); err != nil || info != nil {
			return errors.New("working directory appeared during import")
		}
		return os.Rename(content, j.Target)
	}
	return withImportRoot(j.Target, j.Stage, func(root *os.Root, target, stage string) error {
		for index, move := range j.Moves {
			dest := filepath.Join(target, move.Path)
			source := filepath.Join(stage, "content", move.Path)
			backup := filepath.Join(stage, fmt.Sprintf("backup-%d", index))
			if err := checkMigrationParents(root, dest); err != nil {
				return err
			}
			info, err := root.Lstat(dest)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if (info != nil) != move.Existed {
				return fmt.Errorf("%s changed during import", move.Path)
			}
			if move.Existed {
				if err := root.Rename(dest, backup); err != nil {
					return err
				}
			}
			if err := root.Rename(source, dest); err != nil {
				return err
			}
		}
		return nil
	})
}

func checkMigrationParents(root *os.Root, name string) error {
	for parent := filepath.Dir(name); parent != "."; parent = filepath.Dir(parent) {
		info, err := root.Lstat(parent)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%s: expected a direct parent directory", parent)
		}
	}
	return nil
}

func withImportRoot(target, stage string, apply func(*os.Root, string, string) error) error {
	root, err := os.OpenRoot(filepath.Dir(target))
	if err != nil {
		return err
	}
	defer root.Close()
	return apply(root, filepath.Base(target), filepath.Base(stage))
}

func (j importJournal) rollback() error {
	if j.NewDirectory {
		source := filepath.Join(j.Stage, "content")
		if _, err := os.Lstat(source); errors.Is(err, fs.ErrNotExist) {
			if _, err := os.Lstat(j.Target); errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return os.Rename(j.Target, source)
		} else {
			return err
		}
	}
	return withImportRoot(j.Target, j.Stage, func(root *os.Root, target, stage string) error {
		for index := len(j.Moves) - 1; index >= 0; index-- {
			move := j.Moves[index]
			dest := filepath.Join(target, move.Path)
			source := filepath.Join(stage, "content", move.Path)
			backup := filepath.Join(stage, fmt.Sprintf("backup-%d", index))
			if _, err := root.Lstat(source); errors.Is(err, fs.ErrNotExist) {
				if err := root.Rename(dest, source); err != nil && !errors.Is(err, fs.ErrNotExist) {
					return err
				}
			} else if err != nil {
				return err
			}
			if _, err := root.Lstat(backup); err == nil {
				if err := root.Rename(backup, dest); err != nil {
					return err
				}
			} else if !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		return nil
	})
}

func conflictRevision(value any) string {
	data, _ := json.Marshal(value)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func sortImportConflicts(conflicts []importConflict) {
	slices.SortFunc(conflicts, func(a, b importConflict) int {
		return strings.Compare(a.Kind+"\x00"+a.Path+"\x00"+a.Detail, b.Kind+"\x00"+b.Path+"\x00"+b.Detail)
	})
}
