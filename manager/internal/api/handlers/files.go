package handlers

import (
	"archive/zip"
	"database/sql"
	"encoding/json"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/demimine/manager/internal/config"
	"github.com/go-chi/chi/v5"
)

// how deep we'll recurse through folders when walking links — legit server trees
// never get near this, it's just a backstop against symlink loops
const maxWalkDepth = 64

// latestModTime returns the newest mtime of anything under path. A folder's own
// mtime only bumps when entries are added/removed directly in it, so a change
// two levels down would otherwise look stale. Links are followed so linked
// items report the real file, and depth keeps symlink loops from spinning.
func latestModTime(path string, depth int) time.Time {
	if depth > maxWalkDepth {
		return time.Time{}
	}
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	latest := info.ModTime()
	if !info.IsDir() {
		return latest
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return latest
	}
	for _, e := range entries {
		if t := latestModTime(filepath.Join(path, e.Name()), depth+1); t.After(latest) {
			latest = t
		}
	}
	return latest
}

// already-compressed formats — deflating these just burns CPU for nothing
var zipStoreExts = map[string]bool{
	".jar": true, ".zip": true, ".gz": true, ".tgz": true, ".bz2": true, ".xz": true,
	".7z": true, ".rar": true, ".png": true, ".jpg": true, ".jpeg": true, ".gif": true,
	".webp": true, ".ico": true, ".mca": true, ".mcr": true, ".dat": true,
	".mp3": true, ".ogg": true, ".wav": true, ".mp4": true, ".webm": true,
}

func zipMethodFor(name string) uint16 {
	if zipStoreExts[strings.ToLower(filepath.Ext(name))] {
		return zip.Store
	}
	return zip.Deflate
}

// serveDirAsZip streams a folder to the client as <name>.zip, with the folder
// itself as the top-level entry so it extracts into a single directory
func serveDirAsZip(w http.ResponseWriter, diskPath, name string) {
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name + ".zip"}))

	zw := zip.NewWriter(w)
	if err := writeDirToZip(zw, diskPath, name, 0); err != nil {
		log.Printf("folder download %s: %v", diskPath, err)
	}
	if err := zw.Close(); err != nil {
		log.Printf("folder download %s: %v", diskPath, err)
	}
}

// writeDirToZip adds everything under diskDir to zw with zipDir as the archive prefix.
// Links are followed so linked items ship as real copies of the data.
func writeDirToZip(zw *zip.Writer, diskDir, zipDir string, depth int) error {
	if depth > maxWalkDepth {
		return nil
	}
	entries, err := os.ReadDir(diskDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		diskPath := filepath.Join(diskDir, e.Name())
		zipPath := zipDir + "/" + e.Name()
		info, err := os.Stat(diskPath)
		if err != nil {
			continue // dangling link, nothing to add
		}
		if info.IsDir() {
			dirHeader := &zip.FileHeader{Name: zipPath + "/", Modified: info.ModTime()}
			dirHeader.SetMode(info.Mode())
			if _, err := zw.CreateHeader(dirHeader); err != nil {
				return err
			}
			if err := writeDirToZip(zw, diskPath, zipPath, depth+1); err != nil {
				return err
			}
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if err := addFileToZip(zw, diskPath, zipPath, info); err != nil {
			return err
		}
	}
	return nil
}

func addFileToZip(zw *zip.Writer, diskPath, zipPath string, info os.FileInfo) error {
	header := &zip.FileHeader{Name: zipPath, Method: zipMethodFor(zipPath), Modified: info.ModTime()}
	header.SetMode(info.Mode())
	out, err := zw.CreateHeader(header)
	if err != nil {
		return err
	}
	f, err := os.Open(diskPath)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(out, f)
	return err
}

type FileUploadHandler struct {
	db  *sql.DB
	cfg *config.Config
}

func NewFileUploadHandler(db *sql.DB, cfg *config.Config) *FileUploadHandler {
	return &FileUploadHandler{db: db, cfg: cfg}
}

func (h *FileUploadHandler) Upload(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid server id"})
		return
	}

	var serverName string
	err = h.db.QueryRow("SELECT sanitized_name FROM servers WHERE id = ?", id).Scan(&serverName)
	if err == sql.ErrNoRows {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "server not found"})
		return
	}
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "database error"})
		return
	}

	if err := r.ParseMultipartForm(1 << 30); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "failed to parse multipart form"})
		return
	}

	relativePath := r.URL.Query().Get("path")
	if relativePath == "" {
		relativePath = "/"
	}

	serverPath := filepath.Join(h.cfg.ServersDir, serverName)
	targetDir := filepath.Join(serverPath, filepath.Clean("/"+relativePath))

	if !strings.HasPrefix(targetDir, serverPath) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]string{"error": "access denied"})
		return
	}

	if err := os.MkdirAll(targetDir, 0755); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "failed to create target directory"})
		return
	}

	var uploaded []string

	fileRelativePath := r.FormValue("relative_path")

	for _, files := range r.MultipartForm.File {
		for _, fileHeader := range files {
			uploaded = append(uploaded, h.processUploadedFile(fileHeader, targetDir, fileRelativePath)...)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":  true,
		"uploaded": uploaded,
	})
}

func (h *FileUploadHandler) processUploadedFile(fileHeader *multipart.FileHeader, targetDir string, fileRelativePath string) []string {
	var uploaded []string

	file, err := fileHeader.Open()
	if err != nil {
		return uploaded
	}
	defer file.Close()

	if strings.HasSuffix(strings.ToLower(fileHeader.Filename), ".zip") {
		tempPath := filepath.Join(targetDir, ".upload_temp.zip")
		if err := saveMultipartFile(file, tempPath); err != nil {
			return uploaded
		}
		defer os.Remove(tempPath)

		extracted := extractZip(tempPath, targetDir)
		uploaded = append(uploaded, extracted...)
	} else {
		filename := fileRelativePath
		if filename == "" {
			filename = fileHeader.Filename
		}
		destPath := filepath.Join(targetDir, filepath.Clean(filename))
		cleanTargetDir := filepath.Clean(targetDir)

		if !strings.HasPrefix(destPath, cleanTargetDir+string(os.PathSeparator)) {
			return uploaded
		}

		if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
			return uploaded
		}

		if err := saveMultipartFile(file, destPath); err == nil {
			uploaded = append(uploaded, fileHeader.Filename)
		}
	}

	return uploaded
}

func saveMultipartFile(src multipart.File, dest string) error {
	dst, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer dst.Close()

	_, err = io.Copy(dst, src)
	return err
}

func extractZip(zipPath, destDir string) []string {
	var extracted []string

	reader, err := zip.OpenReader(zipPath)
	if err != nil {
		return extracted
	}
	defer reader.Close()

	for _, file := range reader.File {
		destPath := filepath.Join(destDir, file.Name)

		if !strings.HasPrefix(filepath.Clean(destPath), filepath.Clean(destDir)) {
			continue
		}

		if file.FileInfo().IsDir() {
			os.MkdirAll(destPath, file.Mode())
			continue
		}

		os.MkdirAll(filepath.Dir(destPath), 0755)

		destFile, err := os.OpenFile(destPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, file.Mode())
		if err != nil {
			continue
		}

		srcFile, err := file.Open()
		if err != nil {
			destFile.Close()
			continue
		}

		io.Copy(destFile, srcFile)
		srcFile.Close()
		destFile.Close()

		extracted = append(extracted, file.Name)
	}

	return extracted
}

func (h *FileUploadHandler) UploadProxy(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid proxy id"})
		return
	}

	var proxyName string
	err = h.db.QueryRow("SELECT sanitized_name FROM proxies WHERE id = ?", id).Scan(&proxyName)
	if err == sql.ErrNoRows {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "proxy not found"})
		return
	}
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "database error"})
		return
	}

	if err := r.ParseMultipartForm(1 << 30); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "failed to parse multipart form"})
		return
	}

	relativePath := r.URL.Query().Get("path")
	if relativePath == "" {
		relativePath = "/"
	}

	proxyPath := filepath.Join(h.cfg.ServersDir, proxyName)
	targetDir := filepath.Join(proxyPath, filepath.Clean("/"+relativePath))

	if !strings.HasPrefix(targetDir, proxyPath) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]string{"error": "access denied"})
		return
	}

	if err := os.MkdirAll(targetDir, 0755); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "failed to create target directory"})
		return
	}

	var uploaded []string

	fileRelativePath := r.FormValue("relative_path")

	for _, files := range r.MultipartForm.File {
		for _, fileHeader := range files {
			uploaded = append(uploaded, h.processUploadedFile(fileHeader, targetDir, fileRelativePath)...)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":  true,
		"uploaded": uploaded,
	})
}
