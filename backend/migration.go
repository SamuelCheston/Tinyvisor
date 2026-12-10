package main

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var importIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,95}$`)

type migrationService struct {
	app  *App
	root string
	mu   sync.Mutex
}

type importReceipt struct {
	ImportID  string           `json:"importId"`
	Status    string           `json:"status"`
	Name      string           `json:"name,omitempty"`
	WorkDir   string           `json:"workDir,omitempty"`
	Directory string           `json:"directory,omitempty"`
	ScriptID  string           `json:"scriptId,omitempty"`
	Error     string           `json:"error,omitempty"`
	Revision  string           `json:"revision,omitempty"`
	Conflicts []importConflict `json:"conflicts,omitempty"`
}

type importDecision struct {
	Revision           string            `json:"revision,omitempty"`
	Name               string            `json:"name,omitempty"`
	WorkDir            string            `json:"workDir,omitempty"`
	Directory          string            `json:"directory,omitempty"`
	Replace            bool              `json:"replace,omitempty"`
	UseSharedDirectory bool              `json:"useSharedDirectory,omitempty"`
	Skip               bool              `json:"skip,omitempty"`
	Files              map[string]string `json:"files,omitempty"`
}

func newMigrationService(app *App) (*migrationService, error) {
	root := filepath.Join(filepath.Dir(app.storePath), "imports")
	for _, dir := range []string{root, filepath.Join(root, "inbox"), filepath.Join(root, "requests")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
		if err := os.Chmod(dir, 0700); err != nil {
			return nil, err
		}
	}
	return &migrationService{app: app, root: root}, nil
}

func (s *migrationService) request(id string) string {
	return filepath.Join(s.root, "requests", id)
}

func readMigrationFile(filename string, dest any) error {
	file, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer file.Close()
	return json.NewDecoder(file).Decode(dest)
}

func (s *migrationService) receipt(id string) (importReceipt, error) {
	var receipt importReceipt
	if !importIDPattern.MatchString(id) {
		return receipt, fs.ErrNotExist
	}
	err := readMigrationFile(filepath.Join(s.request(id), "receipt.json"), &receipt)
	return receipt, err
}

func (s *migrationService) saveReceipt(receipt importReceipt) (importReceipt, error) {
	err := writeMigrationJSON(filepath.Join(s.request(receipt.ImportID), "receipt.json"), receipt, 0600)
	return receipt, err
}

func (s *migrationService) submit(input string) (importReceipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	temp, err := os.MkdirTemp(filepath.Join(s.root, "requests"), ".receiving-*")
	if err != nil {
		return importReceipt{}, err
	}
	defer os.RemoveAll(temp)

	m, err := prepareMigrationInput(input, temp)
	if err != nil {
		return importReceipt{}, err
	}
	receipt, err := s.receipt(m.ImportID)
	if err == nil {
		var previous importManifest
		if err := readMigrationFile(filepath.Join(s.request(m.ImportID), bundleManifest), &previous); err != nil {
			return receipt, err
		}
		if conflictRevision(m) != conflictRevision(previous) {
			return receipt, errors.New("importId has already been used for different content")
		}
		if receipt.Status == "queued" {
			return s.apply(m, importDecision{})
		}
		return receipt, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return receipt, err
	}
	if err := writeMigrationJSON(filepath.Join(temp, bundleManifest), m, 0600); err != nil {
		return receipt, err
	}
	receipt = importReceipt{ImportID: m.ImportID, Status: "queued", Name: m.Instance.Name, WorkDir: m.Instance.WorkDir, Directory: m.Directory}
	if err := writeMigrationJSON(filepath.Join(temp, "receipt.json"), receipt, 0600); err != nil {
		return receipt, err
	}
	if err := os.Rename(temp, s.request(m.ImportID)); err != nil {
		return receipt, err
	}
	return s.apply(m, importDecision{})
}

func prepareMigrationInput(input, temp string) (importManifest, error) {
	var m importManifest
	info, err := os.Lstat(input)
	if err != nil {
		return m, err
	}
	var archive func(string) (io.ReadCloser, error)
	var manifest io.ReadCloser
	switch {
	case info.IsDir():
		root, err := os.OpenRoot(input)
		if err != nil {
			return m, err
		}
		defer root.Close()
		manifest, err = root.Open(bundleManifest)
		if err != nil {
			return m, err
		}
		archive = func(name string) (io.ReadCloser, error) { return root.Open(name) }
	case info.Mode().IsRegular() && strings.HasSuffix(input, ".zip"):
		reader, err := zip.OpenReader(input)
		if err != nil {
			return m, err
		}
		defer reader.Close()
		files := make(map[string]*zip.File)
		for _, entry := range reader.File {
			if !entry.Mode().IsRegular() || (entry.Name != bundleManifest && entry.Name != bundlePayload) || files[entry.Name] != nil {
				return m, errors.New("migration bundle must contain only instance.json and workdir.zip")
			}
			files[entry.Name] = entry
		}
		if len(files) != 2 {
			return m, errors.New("migration bundle is missing its manifest or archive")
		}
		manifest, err = files[bundleManifest].Open()
		if err != nil {
			return m, err
		}
		archive = func(name string) (io.ReadCloser, error) {
			if name != bundlePayload {
				return nil, errors.New("invalid bundle archive name")
			}
			return files[name].Open()
		}
	case info.Mode().IsRegular() && strings.HasSuffix(input, ".json"):
		manifest, err = os.Open(input)
		if err != nil {
			return m, err
		}
	default:
		return m, errors.New("expected a migration JSON file, ZIP bundle, or request directory")
	}
	defer manifest.Close()
	if err := readMigrationJSON(manifest, &m); err != nil {
		return m, err
	}
	if m.Version != 1 || !importIDPattern.MatchString(m.ImportID) {
		return m, errors.New("unsupported manifest version or invalid importId")
	}
	if m.Archive != nil {
		name := m.Archive.File
		if archive == nil || !migrationEntryName(name) || filepath.Base(name) != name || !strings.HasSuffix(name, ".zip") {
			return m, errors.New("archive must be a companion ZIP file")
		}
		in, err := archive(name)
		if err != nil {
			return m, err
		}
		defer in.Close()
		payload := filepath.Join(temp, bundlePayload)
		if err := atomicMigrationFile(payload, 0600, func(out *os.File) error {
			return copyBounded(out, in, bundleLimit)
		}); err != nil {
			return m, err
		}
		digest, err := digestFile(payload)
		if err != nil {
			return m, err
		}
		if m.Archive.SHA256 != "" && !strings.EqualFold(m.Archive.SHA256, digest) {
			return m, errors.New("working directory archive checksum mismatch")
		}
		m.Archive.SHA256 = digest
	} else if strings.HasSuffix(input, ".zip") {
		return m, errors.New("migration ZIP manifest does not identify an archive")
	}
	return m, nil
}

func (s *migrationService) decide(id string, decision importDecision) (importReceipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	receipt, err := s.receipt(id)
	if err != nil || receipt.Status != "pending" {
		return receipt, err
	}
	if decision.Revision != receipt.Revision {
		return receipt, errors.New("import preview has changed; review the latest conflicts")
	}
	if decision.Skip {
		receipt.Status = "skipped"
		return s.saveReceipt(receipt)
	}
	var manifest importManifest
	if err := readMigrationFile(filepath.Join(s.request(id), bundleManifest), &manifest); err != nil {
		return receipt, err
	}
	if decision.Name == "" {
		decision.Name = receipt.Name
	}
	if decision.WorkDir == "" {
		decision.WorkDir = receipt.WorkDir
	}
	if decision.Directory == "" {
		decision.Directory = receipt.Directory
	}
	return s.apply(manifest, decision)
}

func validateImportManifest(m importManifest) error {
	if strings.TrimSpace(m.Instance.Name) == "" || strings.TrimSpace(m.Instance.Content) == "" {
		return errors.New("instance name and script content are required")
	}
	if !filepath.IsAbs(m.Instance.WorkDir) {
		return errors.New("working directory must be an absolute path")
	}
	if m.Directory != "useExisting" && m.Directory != "createNew" {
		return errors.New("directory must be useExisting or createNew")
	}
	switch m.Instance.RestartPolicy {
	case "", RestartNever, RestartAlways, RestartUnlessStopped, RestartOnFailure:
		return nil
	default:
		return errors.New("invalid restart policy")
	}
}

func pathWithin(root, name string) bool {
	relative, err := filepath.Rel(root, name)
	return err == nil && filepath.IsLocal(relative)
}

func (s *migrationService) apply(original importManifest, decision importDecision) (importReceipt, error) {
	a := s.app
	a.mutations.Lock()
	defer a.mutations.Unlock()
	if _, err := os.Lstat(filepath.Join(s.request(original.ImportID), "journal.json")); err == nil {
		return importReceipt{}, errors.New("previous import transaction requires recovery")
	} else if !errors.Is(err, fs.ErrNotExist) {
		return importReceipt{}, err
	}
	m := original
	if decision.Name != "" {
		m.Instance.Name = decision.Name
	}
	if decision.WorkDir != "" {
		m.Instance.WorkDir = decision.WorkDir
	}
	if decision.Directory != "" {
		m.Directory = decision.Directory
	}
	m.Instance.Name = strings.TrimSpace(m.Instance.Name)
	m.Instance.WorkDir = strings.TrimSpace(m.Instance.WorkDir)
	receipt := importReceipt{ImportID: m.ImportID, Status: "failed", Name: m.Instance.Name, WorkDir: m.Instance.WorkDir, Directory: m.Directory}
	fail := func(err error) (importReceipt, error) {
		receipt.Error = err.Error()
		return s.saveReceipt(receipt)
	}
	if err := validateImportManifest(m); err != nil {
		return fail(err)
	}
	target := filepath.Clean(m.Instance.WorkDir)
	parent, err := filepath.EvalSymlinks(filepath.Dir(target))
	if err != nil {
		receipt.Conflicts = []importConflict{{Kind: "directory_missing", Path: filepath.Dir(target), Detail: err.Error()}}
		return s.pending(receipt, m)
	}
	target = filepath.Join(parent, filepath.Base(target))
	info, err := pathInfo(target)
	if err != nil {
		return fail(err)
	}
	if info != nil && info.Mode()&os.ModeSymlink != 0 && m.Directory == "useExisting" && m.Archive == nil {
		target, err = filepath.EvalSymlinks(target)
		if err != nil {
			return fail(err)
		}
		info, err = pathInfo(target)
		if err != nil {
			return fail(err)
		}
	}
	m.Instance.WorkDir = target
	receipt.WorkDir = target
	if info != nil && !info.IsDir() {
		receipt.Conflicts = append(receipt.Conflicts, importConflict{Kind: "directory_type", Path: target})
	}
	if info == nil && m.Directory == "useExisting" {
		receipt.Conflicts = append(receipt.Conflicts, importConflict{Kind: "directory_missing", Path: target})
	}
	if info != nil && m.Directory == "createNew" {
		receipt.Conflicts = append(receipt.Conflicts, importConflict{Kind: "directory_exists", Path: target})
	}
	if len(receipt.Conflicts) > 0 {
		return s.pending(receipt, m)
	}
	if m.Archive != nil {
		storeRoot, err := filepath.EvalSymlinks(filepath.Dir(s.root))
		if err != nil {
			return fail(err)
		}
		if pathWithin(target, storeRoot) || pathWithin(filepath.Join(storeRoot, "imports"), target) ||
			pathWithin(filepath.Join(storeRoot, "scripts"), target) || pathWithin(filepath.Join(storeRoot, "logs"), target) {
			return fail(errors.New("archive target overlaps Tinyvisor runtime files"))
		}
	}

	var existing *Script
	a.mu.RLock()
	for _, script := range a.scripts {
		config := script.Config
		if config.Name == m.Instance.Name {
			existing = &config
			receipt.Conflicts = append(receipt.Conflicts, importConflict{Kind: "instance", Detail: config.Name, Fingerprint: conflictRevision(config)})
		}
		if m.Archive != nil && info != nil {
			other, err := filepath.EvalSymlinks(config.WorkDir)
			if err == nil && (pathWithin(other, target) || pathWithin(target, other)) {
				receipt.Conflicts = append(receipt.Conflicts, importConflict{Kind: "shared_directory", Path: target, Detail: config.Name, Fingerprint: config.ID})
			}
		}
	}
	a.mu.RUnlock()
	sortImportConflicts(receipt.Conflicts)

	var journal *importJournal
	var links []string
	var retainStage bool
	if m.Archive != nil || info == nil {
		stage, err := os.MkdirTemp(parent, ".tinyvisor-import-*")
		if err != nil {
			receipt.Conflicts = append(receipt.Conflicts, importConflict{Kind: "directory_unavailable", Path: target, Detail: err.Error()})
			return s.pending(receipt, m)
		}
		defer func() {
			if !retainStage {
				_ = os.RemoveAll(stage)
			}
		}()
		content := filepath.Join(stage, "content")
		if m.Archive != nil {
			if err := extractMigrationZIP(filepath.Join(s.request(m.ImportID), bundlePayload), content); err != nil {
				return fail(err)
			}
			err = filepath.WalkDir(content, func(name string, entry fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if entry.Type()&os.ModeSymlink != 0 {
					relative, err := filepath.Rel(content, name)
					if err != nil {
						return err
					}
					links = append(links, relative)
				}
				return nil
			})
			if err != nil {
				return fail(err)
			}
		} else if err := os.Mkdir(content, 0700); err != nil {
			return fail(err)
		}
		journal = &importJournal{Target: target, Stage: stage, NewDirectory: info == nil}
		if info != nil {
			moves, conflicts, err := planImportMoves(content, target, decision.Files)
			if err != nil {
				return fail(err)
			}
			journal.Moves = moves
			receipt.Conflicts = append(receipt.Conflicts, conflicts...)
		}
	}

	if len(receipt.Conflicts) > 0 && !approvedImport(receipt.Conflicts, m, decision) {
		return s.pending(receipt, m)
	}
	journalPath := filepath.Join(s.request(m.ImportID), "journal.json")
	abort := func(cause error) (importReceipt, error) {
		if journal != nil {
			if err := journal.rollback(); err != nil {
				return receipt, fmt.Errorf("%w; rollback pending: %w", cause, err)
			}
			if err := os.Remove(journalPath); err != nil {
				return receipt, err
			}
			retainStage = false
		}
		return fail(cause)
	}
	if journal != nil {
		if err := writeMigrationJSON(journalPath, journal, 0600); err != nil {
			return fail(err)
		}
		retainStage = true
		if err := journal.apply(); err != nil {
			return abort(err)
		}
		installedLinks := links
		if !journal.NewDirectory {
			installedLinks = nil
			for _, link := range links {
				for _, move := range journal.Moves {
					if pathWithin(move.Path, link) {
						installedLinks = append(installedLinks, link)
						break
					}
				}
			}
		}
		if err := validateMigrationLinks(target, installedLinks); err != nil {
			return abort(err)
		}
	}
	id, err := a.commitImportedScript(m, existing)
	if err != nil {
		return abort(err)
	}
	receipt.Status = "imported"
	receipt.ScriptID = id
	receipt.Conflicts = nil
	result, err := s.saveReceipt(receipt)
	if err != nil {
		return result, err
	}
	if journal != nil {
		if err := os.Remove(journalPath); err != nil {
			return result, err
		}
		retainStage = false
	}
	_ = os.Remove(filepath.Join(s.request(m.ImportID), bundlePayload))
	return result, nil
}

func (s *migrationService) pending(receipt importReceipt, m importManifest) (importReceipt, error) {
	receipt.Status = "pending"
	receipt.Revision = conflictRevision([]any{m, receipt.Conflicts})
	return s.saveReceipt(receipt)
}

func approvedImport(conflicts []importConflict, m importManifest, decision importDecision) bool {
	if decision.Revision != conflictRevision([]any{m, conflicts}) {
		return false
	}
	for _, conflict := range conflicts {
		switch conflict.Kind {
		case "instance":
			if !decision.Replace {
				return false
			}
		case "shared_directory":
			if !decision.UseSharedDirectory {
				return false
			}
		case "file":
			option := decision.Files[conflict.Path]
			if option != "keep" && option != "overwrite" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (a *App) commitImportedScript(m importManifest, existing *Script) (string, error) {
	payload, err := validatePayload(m.Instance)
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	id := generateID()
	now := time.Now()
	config := Script{ID: id, Name: payload.Name, WorkDir: payload.WorkDir, Content: payload.Content,
		AutoStart: payload.AutoStart, RestartPolicy: payload.RestartPolicy, CreatedAt: now, UpdatedAt: now,
		ImportID: m.ImportID}
	if existing != nil {
		id = existing.ID
		config.ID = id
		config.CreatedAt = existing.CreatedAt
		a.scripts[id].Config = config
	} else {
		a.scripts[id] = &ManagedScript{Config: config, Status: "stopped",
			Logs: []LogEntry{}, Subscribers: make(map[chan LogEntry]struct{}), TermSubs: make(map[chan []byte]struct{})}
	}
	if err := a.saveScriptsLocked(); err != nil {
		if existing != nil {
			a.scripts[id].Config = *existing
		} else {
			delete(a.scripts, id)
		}
		return "", err
	}
	return id, nil
}

func (s *migrationService) recover() error {
	entries, err := os.ReadDir(filepath.Join(s.root, "requests"))
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !importIDPattern.MatchString(entry.Name()) {
			continue
		}
		id := entry.Name()
		dir := s.request(id)
		journalPath := filepath.Join(dir, "journal.json")
		var journal importJournal
		journalErr := readMigrationFile(journalPath, &journal)
		if journalErr != nil && !errors.Is(journalErr, fs.ErrNotExist) {
			return journalErr
		}
		var committed *Script
		for _, script := range s.app.scripts {
			if script.Config.ImportID == id {
				config := script.Config
				committed = &config
				break
			}
		}
		receipt, err := s.receipt(id)
		if err != nil {
			return err
		}
		if committed != nil && receipt.Status != "imported" {
			receipt.Status, receipt.ScriptID = "imported", committed.ID
			receipt.Name, receipt.WorkDir = committed.Name, committed.WorkDir
			receipt.Revision, receipt.Error, receipt.Conflicts = "", "", nil
			if _, err := s.saveReceipt(receipt); err != nil {
				return err
			}
		}
		if journalErr == nil {
			if committed == nil && receipt.Status != "imported" {
				if err := journal.rollback(); err != nil {
					return err
				}
			}
			if err := os.Remove(journalPath); err != nil {
				return err
			}
			if err := os.RemoveAll(journal.Stage); err != nil {
				return err
			}
		}
		if receipt.Status == "imported" {
			_ = os.Remove(filepath.Join(dir, bundlePayload))
		}
	}
	return nil
}
