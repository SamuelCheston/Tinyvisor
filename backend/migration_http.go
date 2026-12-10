package main

import (
	"archive/zip"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

func (s *migrationService) watch() {
	inbox := filepath.Join(s.root, "inbox")
	s.resumeQueued()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		s.scanImports(inbox)
		<-ticker.C
	}
}

func (s *migrationService) resumeQueued() {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(filepath.Join(s.root, "requests"))
	if err != nil {
		return
	}
	for _, entry := range entries {
		receipt, err := s.receipt(entry.Name())
		if err != nil || receipt.Status != "queued" {
			continue
		}
		var manifest importManifest
		err = readMigrationFile(filepath.Join(s.request(receipt.ImportID), bundleManifest), &manifest)
		if err == nil {
			_, err = s.apply(manifest, importDecision{})
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "Tinyvisor import %s: %v\n", receipt.ImportID, err)
		}
	}
}

func (s *migrationService) scanImports(inbox string) {
	entries, err := os.ReadDir(inbox)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		resolution := strings.HasSuffix(name, ".decision.json")
		if strings.HasPrefix(name, ".") || (!entry.IsDir() && !strings.HasSuffix(name, ".tinyvisor.json") &&
			!strings.HasSuffix(name, ".tinyvisor.zip") && !resolution) {
			continue
		}
		filename := filepath.Join(inbox, name)
		if _, err := os.Lstat(filename + ".error"); err == nil {
			continue
		}
		if resolution {
			err = s.receiveDecisionFile(filename, strings.TrimSuffix(name, ".decision.json"))
		} else {
			_, err = s.submit(filename)
		}
		if err != nil {
			_ = writeMigrationJSON(filename+".error", map[string]string{"error": err.Error()}, 0600)
			continue
		}
		if err := os.RemoveAll(filename); err != nil {
			fmt.Fprintf(os.Stderr, "Tinyvisor import inbox: %v\n", err)
		}
	}
}

func (s *migrationService) receiveDecisionFile(filename, id string) error {
	info, err := os.Lstat(filename)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("expected a regular decision file")
	}
	file, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer file.Close()
	var decision importDecision
	if err := readMigrationJSON(file, &decision); err != nil {
		return err
	}
	_, err = s.decide(id, decision)
	return err
}

func (s *migrationService) registerRoutes(api *gin.RouterGroup) {
	api.GET("/scripts/:id/export", s.exportHTTP)
	api.GET("/imports", func(c *gin.Context) {
		entries, err := os.ReadDir(filepath.Join(s.root, "requests"))
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		receipts := make([]importReceipt, 0)
		for _, entry := range entries {
			receipt, err := s.receipt(entry.Name())
			if err == nil {
				receipts = append(receipts, receipt)
			}
		}
		c.JSON(http.StatusOK, gin.H{"imports": receipts})
	})
	api.GET("/imports/:id", func(c *gin.Context) {
		receipt, err := s.receipt(c.Param("id"))
		migrationResponse(c, receipt, err)
	})
	api.POST("/imports", s.importHTTP)
	api.POST("/imports/:id/decision", func(c *gin.Context) {
		var decision importDecision
		if err := readMigrationJSON(c.Request.Body, &decision); err != nil {
			migrationResponse(c, importReceipt{}, err)
			return
		}
		receipt, err := s.decide(c.Param("id"), decision)
		migrationResponse(c, receipt, err)
	})
}

func migrationResponse(c *gin.Context, receipt importReceipt, err error) {
	c.Header("Cache-Control", "no-store")
	if err == nil {
		c.JSON(http.StatusOK, receipt)
		return
	}
	status := http.StatusBadRequest
	if errors.Is(err, fs.ErrNotExist) && receipt.ImportID == "" {
		status = http.StatusNotFound
	}
	c.JSON(status, gin.H{"error": err.Error()})
}

func (s *migrationService) importHTTP(c *gin.Context) {
	temp, err := os.MkdirTemp(s.root, ".upload-*")
	if err != nil {
		migrationResponse(c, importReceipt{}, err)
		return
	}
	defer os.RemoveAll(temp)
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, bundleLimit+4*manifestLimit)
	var source string
	switch c.ContentType() {
	case "application/json":
		source = filepath.Join(temp, "input.json")
		err = writeMigrationUpload(source, c.Request.Body, manifestLimit)
	case "application/zip", "application/octet-stream":
		source = filepath.Join(temp, "input.zip")
		err = writeMigrationUpload(source, c.Request.Body, bundleLimit+2*manifestLimit)
	case "multipart/form-data":
		source = temp
		err = receiveMigrationParts(c.Request, temp)
	default:
		err = errors.New("upload a Tinyvisor JSON manifest or ZIP bundle")
	}
	if err != nil {
		migrationResponse(c, importReceipt{}, err)
		return
	}
	receipt, err := s.submit(source)
	migrationResponse(c, receipt, err)
}

func receiveMigrationParts(request *http.Request, dir string) error {
	reader, err := request.MultipartReader()
	if err != nil {
		return err
	}
	var manifest, archive bool
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		field, filename := part.FormName(), part.FileName()
		var limit int64
		switch {
		case field == "manifest" && !manifest:
			manifest = true
			filename, limit = bundleManifest, manifestLimit
		case field == "archive" && !archive && migrationEntryName(filename) &&
			filepath.Base(filename) == filename && strings.HasSuffix(filename, ".zip"):
			archive = true
			limit = bundleLimit
		default:
			return errors.New("expected one manifest and at most one companion ZIP")
		}
		err = writeMigrationUpload(filepath.Join(dir, filename), part, limit)
		_ = part.Close()
		if err != nil {
			return err
		}
	}
	if !manifest {
		return errors.New("manifest is required")
	}
	return nil
}

func writeMigrationUpload(filename string, in io.Reader, limit int64) error {
	return atomicMigrationFile(filename, 0600, func(file *os.File) error { return copyBounded(file, in, limit) })
}

func (s *migrationService) exportHTTP(c *gin.Context) {
	s.app.mu.RLock()
	item := s.app.scripts[c.Param("id")]
	var script Script
	if item != nil {
		script = item.Config
	}
	s.app.mu.RUnlock()
	if item == nil {
		migrationResponse(c, importReceipt{}, fs.ErrNotExist)
		return
	}

	token := make([]byte, 16)
	if _, err := rand.Read(token); err != nil {
		migrationResponse(c, importReceipt{}, err)
		return
	}
	m := importManifest{
		Version: 1, ImportID: hex.EncodeToString(token), Directory: "useExisting",
		Instance: ScriptPayload{Name: script.Name, WorkDir: script.WorkDir, Content: script.Content,
			AutoStart: script.AutoStart, RestartPolicy: script.RestartPolicy},
	}
	if err := validateImportManifest(m); err != nil {
		migrationResponse(c, importReceipt{}, err)
		return
	}
	base := strings.NewReplacer("/", "-", "\\", "-", "\r", "-", "\n", "-").Replace(script.Name)
	c.Header("Cache-Control", "no-store")
	switch c.DefaultQuery("format", "json") {
	case "json":
		data, err := json.MarshalIndent(m, "", "  ")
		if err != nil || len(data) > manifestLimit {
			migrationResponse(c, importReceipt{}, errors.New("manifest exceeds size limit"))
			return
		}
		c.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": base + ".tinyvisor.json"}))
		c.Data(http.StatusOK, "application/json", data)
	case "zip":
		file, err := s.exportBundle(m)
		if err != nil {
			migrationResponse(c, importReceipt{}, err)
			return
		}
		defer os.Remove(file.Name())
		defer file.Close()
		c.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": base + ".tinyvisor.zip"}))
		c.Header("Content-Type", "application/zip")
		http.ServeContent(c.Writer, c.Request, base+".tinyvisor.zip", time.Time{}, file)
	default:
		migrationResponse(c, importReceipt{}, errors.New("format must be json or zip"))
	}
}

func (s *migrationService) exportBundle(m importManifest) (*os.File, error) {
	root, err := filepath.EvalSymlinks(s.root)
	if err != nil {
		return nil, err
	}
	workDir, err := filepath.EvalSymlinks(m.Instance.WorkDir)
	if err != nil {
		return nil, err
	}
	runtimeRoot := filepath.Dir(root)
	if pathWithin(workDir, runtimeRoot) || pathWithin(root, workDir) ||
		pathWithin(filepath.Join(runtimeRoot, "scripts"), workDir) || pathWithin(filepath.Join(runtimeRoot, "logs"), workDir) {
		return nil, errors.New("working directory overlaps Tinyvisor runtime files")
	}
	payload, err := os.CreateTemp(s.root, ".export-payload-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(payload.Name())
	defer payload.Close()
	if err := writeWorkDirZIP(payload, workDir); err != nil {
		return nil, err
	}
	digest, err := digestFile(payload.Name())
	if err != nil {
		return nil, err
	}
	m.Directory = "createNew"
	m.Archive = &importArchive{File: bundlePayload, SHA256: digest}
	descriptor, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	if len(descriptor) > manifestLimit {
		return nil, errors.New("manifest exceeds size limit")
	}
	if _, err := payload.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}

	output, err := os.CreateTemp(s.root, ".export-bundle-*")
	if err != nil {
		return nil, err
	}
	success := false
	defer func() {
		if !success {
			output.Close()
			os.Remove(output.Name())
		}
	}()
	writer := zip.NewWriter(output)
	entry, err := writer.Create(bundleManifest)
	if err != nil {
		return nil, err
	}
	if _, err := entry.Write(descriptor); err != nil {
		return nil, err
	}
	entry, err = writer.CreateHeader(&zip.FileHeader{Name: bundlePayload, Method: zip.Store})
	if err != nil {
		return nil, err
	}
	if err := copyBounded(entry, payload, bundleLimit); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	if _, err := output.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	success = true
	return output, nil
}
