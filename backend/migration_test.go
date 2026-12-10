package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
)

func migrationTestService(t *testing.T) *migrationService {
	t.Helper()
	service, err := newMigrationService(newTestApp(t))
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func migrationTestManifest(id, directory string) importManifest {
	return importManifest{
		Version: 1, ImportID: id, Directory: "createNew",
		Instance: ScriptPayload{Name: "example", WorkDir: directory,
			Content: "exec ./current/example", RestartPolicy: RestartUnlessStopped, AutoStart: true},
	}
}

func migrationTestWrite(t *testing.T, file, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(file, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func TestMigrationExportRoundTrip(t *testing.T) {
	source := migrationTestService(t)
	work := t.TempDir()
	if err := os.MkdirAll(filepath.Join(work, "releases", "1"), 0750); err != nil {
		t.Fatal(err)
	}
	migrationTestWrite(t, filepath.Join(work, "releases", "1", "example"), "#!/bin/sh\necho READY\n", 0755)
	migrationTestWrite(t, filepath.Join(work, ".config"), "settings", 0600)
	if err := os.Symlink("releases/1", filepath.Join(work, "current")); err != nil {
		t.Fatal(err)
	}
	m := migrationTestManifest("source-export", work)
	view, err := source.app.createScript(m.Instance)
	if err != nil {
		t.Fatal(err)
	}

	router := gin.New()
	source.registerRoutes(router.Group("/api"))
	destination := migrationTestService(t)
	receiver := gin.New()
	destination.registerRoutes(receiver.Group("/api"))

	zipResponse := httptest.NewRecorder()
	router.ServeHTTP(zipResponse, httptest.NewRequest(http.MethodGet, "/api/scripts/"+view.ID+"/export?format=zip", nil))
	if zipResponse.Code != http.StatusOK {
		t.Fatal(zipResponse.Body.String())
	}

	upload := func() importReceipt {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "/api/imports", bytes.NewReader(zipResponse.Body.Bytes()))
		request.Header.Set("Content-Type", "application/zip")
		response := httptest.NewRecorder()
		receiver.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatal(response.Body.String())
		}
		var receipt importReceipt
		if err := json.Unmarshal(response.Body.Bytes(), &receipt); err != nil {
			t.Fatal(err)
		}
		return receipt
	}
	// The original path still exists. Renaming simulates an empty destination
	// with the same path and confirms that submission immediately restores it.
	if err := os.Rename(work, filepath.Join(t.TempDir(), "backup")); err != nil {
		t.Fatal(err)
	}
	receipt := upload()
	if receipt.Status != "imported" {
		t.Fatalf("receipt: %+v", receipt)
	}
	content, err := os.ReadFile(filepath.Join(work, ".config"))
	if err != nil || string(content) != "settings" {
		t.Fatalf("config %q: %v", content, err)
	}
	info, err := os.Stat(filepath.Join(work, "current", "example"))
	if err != nil || info.Mode().Perm() != 0755 {
		t.Fatalf("executable %v: %v", info, err)
	}
	if link, err := os.Readlink(filepath.Join(work, "current")); err != nil || link != "releases/1" {
		t.Fatalf("link %q: %v", link, err)
	}
	if replay := upload(); replay.Status != "imported" || replay.ScriptID != receipt.ScriptID {
		t.Fatalf("duplicate import: %+v", replay)
	}
	if scripts := destination.app.listScripts(); len(scripts) != 1 || scripts[0].RestartPolicy != m.Instance.RestartPolicy ||
		scripts[0].Content != m.Instance.Content || !scripts[0].AutoStart || scripts[0].Status != "stopped" {
		t.Fatalf("restored scripts: %+v", scripts)
	}

	jsonResponse := httptest.NewRecorder()
	router.ServeHTTP(jsonResponse, httptest.NewRequest(http.MethodGet, "/api/scripts/"+view.ID+"/export?format=json", nil))
	if jsonResponse.Code != http.StatusOK {
		t.Fatal(jsonResponse.Body.String())
	}
	native := migrationTestService(t)
	inbox := filepath.Join(native.root, "inbox")
	migrationTestWrite(t, filepath.Join(inbox, "export.tinyvisor.json"), jsonResponse.Body.String(), 0600)
	native.scanImports(inbox)
	if scripts := native.app.listScripts(); len(scripts) != 1 || scripts[0].WorkDir != work {
		t.Fatalf("native JSON import: %+v", scripts)
	}
}

func TestMigrationConfirmationUsesCurrentConflicts(t *testing.T) {
	service := migrationTestService(t)
	target := t.TempDir()
	item := filepath.Join(target, "settings")
	migrationTestWrite(t, item, "original", 0600)
	input := t.TempDir()
	m := migrationTestManifest("conflict", target)
	m.Directory = "useExisting"
	m.Archive = &importArchive{File: bundlePayload}
	if err := writeMigrationJSON(filepath.Join(input, bundleManifest), m, 0600); err != nil {
		t.Fatal(err)
	}
	if err := atomicMigrationFile(filepath.Join(input, bundlePayload), 0600, func(file *os.File) error {
		w := zip.NewWriter(file)
		for name, contents := range map[string]string{"settings": "replacement", "new.txt": "created"} {
			entry, err := w.Create(name)
			if err != nil {
				return err
			}
			if _, err := io.WriteString(entry, contents); err != nil {
				return err
			}
		}
		return w.Close()
	}); err != nil {
		t.Fatal(err)
	}
	receipt, err := service.submit(input)
	if err != nil || receipt.Status != "pending" || len(receipt.Conflicts) != 1 {
		t.Fatalf("preview %+v: %v", receipt, err)
	}
	if _, err := os.Stat(filepath.Join(target, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("premature write: %v", err)
	}

	migrationTestWrite(t, item, "changed since preview", 0600)
	decision := importDecision{Revision: receipt.Revision, Files: map[string]string{"settings": "overwrite"}}
	receipt, err = service.decide(m.ImportID, decision)
	if err != nil || receipt.Status != "pending" || receipt.Revision == decision.Revision {
		t.Fatalf("stale decision %+v: %v", receipt, err)
	}
	decision.Revision = receipt.Revision
	receipt, err = service.decide(m.ImportID, decision)
	if err != nil || receipt.Status != "imported" {
		t.Fatalf("confirmation %+v: %v", receipt, err)
	}
	for name, want := range map[string]string{"settings": "replacement", "new.txt": "created"} {
		got, err := os.ReadFile(filepath.Join(target, name))
		if err != nil || string(got) != want {
			t.Fatalf("%s: %q %v", name, got, err)
		}
	}
}

func TestMigrationChecksumRejectsBeforeWritingDestination(t *testing.T) {
	service := migrationTestService(t)
	input := t.TempDir()
	target := filepath.Join(t.TempDir(), "restore")
	m := migrationTestManifest("bad-checksum", target)
	m.Archive = &importArchive{File: bundlePayload, SHA256: "bad"}
	migrationTestWrite(t, filepath.Join(input, bundlePayload), "mismatched archive", 0600)
	if err := writeMigrationJSON(filepath.Join(input, bundleManifest), m, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := service.submit(input); err == nil {
		t.Fatal("invalid checksum accepted")
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("unexpected target: %v", err)
	}
	if len(service.app.listScripts()) != 0 {
		t.Fatal("unexpected registration")
	}
}

func TestMigrationRecoveryRollsBackUncommittedFiles(t *testing.T) {
	service := migrationTestService(t)
	target := t.TempDir()
	stage, err := os.MkdirTemp(filepath.Dir(target), ".tinyvisor-import-*")
	if err != nil {
		t.Fatal(err)
	}
	content := filepath.Join(stage, "content")
	if err := os.Mkdir(content, 0700); err != nil {
		t.Fatal(err)
	}
	migrationTestWrite(t, filepath.Join(content, "existing"), "after", 0600)
	migrationTestWrite(t, filepath.Join(content, "added"), "added", 0600)
	migrationTestWrite(t, filepath.Join(target, "existing"), "before", 0600)
	id := "crash-before-commit"
	if err := os.Mkdir(service.request(id), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := service.saveReceipt(importReceipt{ImportID: id, Status: "queued"}); err != nil {
		t.Fatal(err)
	}
	journal := importJournal{Target: target, Stage: stage, Moves: []importMove{{Path: "existing", Existed: true}, {Path: "added"}}}
	if err := writeMigrationJSON(filepath.Join(service.request(id), "journal.json"), journal, 0600); err != nil {
		t.Fatal(err)
	}
	if err := journal.apply(); err != nil {
		t.Fatal(err)
	}
	if err := service.recover(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(target, "existing"))
	if err != nil || string(got) != "before" {
		t.Fatalf("rollback: %q %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(target, "added")); !os.IsNotExist(err) {
		t.Fatalf("new file not removed: %v", err)
	}
}
