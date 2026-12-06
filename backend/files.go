package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
)

const maxTextFileSize = 1 << 20

var (
	errFileTooLarge = errors.New("文件超过 1 MiB")
	errNotText      = errors.New("仅支持 UTF-8 纯文本文件")
	errFileChanged  = errors.New("文件已被修改，请重新打开后再保存")
)

type fileEntry struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	Directory bool   `json:"directory"`
}

type textFile struct {
	Content  string `json:"content"`
	Revision string `json:"revision"`
}

func (a *App) registerFileRoutes(api *gin.RouterGroup) {
	files := api.Group("/files")
	files.Use(func(c *gin.Context) {
		// Avoid accepting a long-lived file access key in URLs.
		if c.GetHeader("X-Minivisor-Key") == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "需要配对密钥"})
			return
		}
		c.Header("Cache-Control", "no-store")
		c.Next()
	})

	files.GET("/directory", func(c *gin.Context) {
		path, ok := requestFilePath(c, "/")
		if !ok {
			return
		}
		entries, err := listFileDirectory(path)
		if err != nil {
			respondFileError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"entries": entries})
	})

	files.GET("/text", func(c *gin.Context) {
		path, ok := requestFilePath(c, "")
		if !ok {
			return
		}
		root, name, err := openFileParent(path)
		if err != nil {
			respondFileError(c, err)
			return
		}
		defer root.Close()

		file, info, err := openRegularFile(root, name, os.O_RDONLY)
		if err != nil {
			respondFileError(c, err)
			return
		}
		defer file.Close()

		content, err := readTextFile(file, info)
		if err != nil {
			respondFileError(c, err)
			return
		}
		c.JSON(http.StatusOK, textFile{Content: string(content), Revision: fileRevision(content)})
	})

	files.PUT("/text", func(c *gin.Context) {
		path, ok := requestFilePath(c, "")
		if !ok {
			return
		}
		var payload struct {
			Content  *string `json:"content"`
			Revision string  `json:"revision"`
		}
		// A JSON string can use up to six bytes per ASCII character.
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 6*maxTextFileSize+1024)
		if err := c.ShouldBindJSON(&payload); err != nil {
			var sizeError *http.MaxBytesError
			if errors.As(err, &sizeError) {
				respondFileError(c, errFileTooLarge)
				return
			}
			c.JSON(http.StatusBadRequest, gin.H{"error": "无效的文件内容"})
			return
		}
		if payload.Content == nil || payload.Revision == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "缺少文件内容或版本"})
			return
		}

		content := []byte(*payload.Content)
		if err := validateText(content); err != nil {
			respondFileError(c, err)
			return
		}
		a.fileMu.Lock()
		err := saveTextFile(path, payload.Revision, content)
		a.fileMu.Unlock()
		if err != nil {
			respondFileError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"revision": fileRevision(content)})
	})
}

func requestFilePath(c *gin.Context, fallback string) (string, bool) {
	path := c.DefaultQuery("path", fallback)
	if !filepath.IsAbs(path) || bytes.IndexByte([]byte(path), 0) >= 0 || !utf8.ValidString(path) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "需要有效的绝对路径"})
		return "", false
	}
	return filepath.Clean(path), true
}

func listFileDirectory(path string) ([]fileEntry, error) {
	children, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	entries := make([]fileEntry, 0, len(children))
	for _, child := range children {
		if !utf8.ValidString(child.Name()) {
			continue
		}
		childPath := filepath.Join(path, child.Name())
		mode := child.Type()
		if mode&os.ModeSymlink != 0 {
			info, err := os.Stat(childPath)
			if err != nil {
				continue
			}
			mode = info.Mode()
		}
		if mode.IsDir() || mode.IsRegular() {
			entries = append(entries, fileEntry{child.Name(), childPath, mode.IsDir()})
		}
	}
	// ReadDir sorts by name. Keep that order within directories and files.
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Directory && !entries[j].Directory })
	return entries, nil
}

func openFileParent(path string) (*os.Root, string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, "", err
	}
	root, err := os.OpenRoot(filepath.Dir(resolved))
	return root, filepath.Base(resolved), err
}

func openRegularFile(root *os.Root, name string, flags int) (*os.File, fs.FileInfo, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, errNotText
	}
	file, err := root.OpenFile(name, flags|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, err
	}
	opened, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, nil, err
	}
	if !os.SameFile(info, opened) {
		file.Close()
		return nil, nil, errFileChanged
	}
	return file, opened, nil
}

func readTextFile(file *os.File, info fs.FileInfo) ([]byte, error) {
	if info.Size() > maxTextFileSize {
		return nil, errFileTooLarge
	}
	content, err := io.ReadAll(io.LimitReader(file, maxTextFileSize+1))
	if err != nil {
		return nil, err
	}
	return content, validateText(content)
}

func validateText(content []byte) error {
	if len(content) > maxTextFileSize {
		return errFileTooLarge
	}
	if !utf8.Valid(content) || bytes.IndexByte(content, 0) >= 0 {
		return errNotText
	}
	return nil
}

func fileRevision(content []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(content))
}

func saveTextFile(path, revision string, content []byte) error {
	root, name, err := openFileParent(path)
	if err != nil {
		return err
	}
	defer root.Close()

	// Opening for writing checks the target's permissions without truncating it.
	file, info, err := openRegularFile(root, name, os.O_RDWR)
	if err != nil {
		return err
	}
	defer file.Close()
	current, err := readTextFile(file, info)
	if err != nil {
		return err
	}
	if fileRevision(current) != revision {
		return errFileChanged
	}
	if bytes.Equal(current, content) {
		return nil
	}

	tempName := ".minivisor-" + generateRandomString(32)
	temp, err := root.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(tempName)
	defer temp.Close()

	if _, err := temp.Write(content); err != nil {
		return err
	}
	if err := copyFilePermissions(temp, info); err != nil {
		return err
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}

	latest, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !os.SameFile(info, latest) || info.Size() != latest.Size() || info.ModTime() != latest.ModTime() || info.Mode() != latest.Mode() {
		return errFileChanged
	}
	return root.Rename(tempName, name)
}

func copyFilePermissions(temp *os.File, original fs.FileInfo) error {
	tempInfo, err := temp.Stat()
	if err != nil {
		return err
	}
	from := original.Sys().(*syscall.Stat_t)
	to := tempInfo.Sys().(*syscall.Stat_t)
	if from.Uid != to.Uid || from.Gid != to.Gid {
		if err := temp.Chown(int(from.Uid), int(from.Gid)); err != nil {
			return err
		}
	}
	return temp.Chmod(original.Mode())
}

func respondFileError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, errFileTooLarge):
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": err.Error()})
	case errors.Is(err, errNotText):
		c.JSON(http.StatusUnsupportedMediaType, gin.H{"error": err.Error()})
	case errors.Is(err, errFileChanged):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
	case errors.Is(err, fs.ErrNotExist):
		c.JSON(http.StatusNotFound, gin.H{"error": "文件或目录不存在"})
	case errors.Is(err, fs.ErrPermission):
		c.JSON(http.StatusForbidden, gin.H{"error": "进程没有访问权限"})
	case errors.Is(err, syscall.ENOTDIR):
		c.JSON(http.StatusBadRequest, gin.H{"error": "路径不是目录"})
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "文件操作失败"})
	}
}
