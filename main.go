package main

/*
#cgo CFLAGS: -Wno-discarded-qualifiers
*/
import "C"

import (
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
	_ "github.com/mattn/go-sqlite3"
)

var rootDir string
var authUsername string
var authPassword string
var db *sql.DB

type FileEntry struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	IsDir   bool      `json:"isDir"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"modTime"`
}

func main() {
	_ = godotenv.Load()

	flag.StringVar(&rootDir, "root", os.Getenv("APP_ROOT_DIR"), "root directory to serve")
	addr := flag.String("addr", ":8080", "address to listen on")
	flag.StringVar(&authUsername, "username", os.Getenv("APP_USERNAME"), "login username")
	flag.StringVar(&authPassword, "password", os.Getenv("APP_PASSWORD"), "login password")
	flag.Parse()

	if authUsername == "" {
		authUsername = "admin"
	}
	if authPassword == "" {
		authPassword = "welcome123"
	}
	if rootDir == "" {
		rootDir = "./data"
	}

	if err := os.MkdirAll(rootDir, 0755); err != nil {
		panic(fmt.Errorf("failed to create root directory: %w", err))
	}

	abs, err := filepath.Abs(rootDir)
	if err != nil {
		panic(err)
	}
	rootDir = abs
	if err := initDB(filepath.Join(rootDir, ".unsafe0server.db")); err != nil {
		panic(err)
	}

	http.HandleFunc("/api/login", loginHandler)
	http.HandleFunc("/api/me", meHandler)
	http.Handle("/api/list", authHandler(http.HandlerFunc(listHandler)))
	http.Handle("/api/thumb", authHandler(http.HandlerFunc(thumbHandler)))
	http.Handle("/api/upload", authHandler(http.HandlerFunc(uploadHandler)))
	http.Handle("/api/delete", authHandler(http.HandlerFunc(deleteHandler)))
	http.Handle("/api/rename", authHandler(http.HandlerFunc(renameHandler)))
	http.Handle("/api/mkdir", authHandler(http.HandlerFunc(mkdirHandler)))
	http.Handle("/api/track", authHandler(http.HandlerFunc(trackHandler)))
	http.Handle("/api/dashboard", authHandler(http.HandlerFunc(dashboardHandler)))
	// serve files under /files/* (protected)
	filesHandler := http.StripPrefix("/files/", http.FileServer(http.Dir(rootDir)))
	http.Handle("/files/", authHandler(filesHandler))
	// serve web UI
	http.Handle("/", http.FileServer(http.Dir("./web")))

	fmt.Printf("Serving root: %s\n", rootDir)
	fmt.Printf("Open http://localhost%s in your browser\n", *addr)
	if err := http.ListenAndServe(*addr, nil); err != nil {
		panic(err)
	}
}

func initDB(path string) error {
	dbConn, err := sql.Open("sqlite3", path)
	if err != nil {
		return err
	}
	if err := dbConn.Ping(); err != nil {
		return err
	}
	_, err = dbConn.Exec(`
CREATE TABLE IF NOT EXISTS events (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  ts INTEGER NOT NULL,
  type TEXT NOT NULL,
  path TEXT NOT NULL,
  size INTEGER NOT NULL DEFAULT 0,
  meta TEXT NOT NULL DEFAULT '',
  client TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_events_ts ON events(ts);
CREATE INDEX IF NOT EXISTS idx_events_type ON events(type);
CREATE INDEX IF NOT EXISTS idx_events_path ON events(path);
`)
	if err != nil {
		return err
	}
	db = dbConn
	return nil
}

type LoginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func isAuthenticated(r *http.Request) bool {
	cookie, err := r.Cookie("auth")
	if err != nil {
		return false
	}
	return cookie.Value == "1"
}

func authHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isAuthenticated(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func loginHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req LoginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	if req.Username != authUsername || req.Password != authPassword {
		http.Error(w, "invalid credentials", http.StatusUnauthorized)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "auth",
		Value:    "1",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	w.WriteHeader(http.StatusOK)
}

func meHandler(w http.ResponseWriter, r *http.Request) {
	if !isAuthenticated(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"ok": true})
}

type PathRequest struct {
	Path string `json:"path"`
}

type RenameRequest struct {
	Path    string `json:"path"`
	NewName string `json:"newName"`
}

type TrackRequest struct {
	Type string `json:"type"`
	Path string `json:"path"`
	Size int64  `json:"size"`
	Meta string `json:"meta"`
}

type DashboardEvent struct {
	Type string `json:"type"`
	Path string `json:"path"`
	TS   int64  `json:"ts"`
	Size int64  `json:"size"`
}

type DashboardTop struct {
	Path  string `json:"path"`
	Count int    `json:"count"`
}

type DashboardTypeStat struct {
	Ext   string `json:"ext"`
	Count int64  `json:"count"`
	Bytes int64  `json:"bytes"`
}

type DashboardResponse struct {
	FileCount   int64               `json:"fileCount"`
	FolderCount int64               `json:"folderCount"`
	TotalBytes  int64               `json:"totalBytes"`
	Recent      []DashboardEvent    `json:"recent"`
	TopViewed   []DashboardTop      `json:"topViewed"`
	Types       []DashboardTypeStat `json:"types"`
}

func listHandler(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p := q.Get("path")
	fsPath, ok := resolvePath(p)
	if !ok {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}

	f, err := os.Open(fsPath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer f.Close()
	infos, err := f.Readdir(0)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	entries := make([]FileEntry, 0, len(infos))
	for _, fi := range infos {
		entries = append(entries, FileEntry{
			Name:    fi.Name(),
			Path:    filepath.ToSlash(filepath.Join(p, fi.Name())),
			IsDir:   fi.IsDir(),
			Size:    fi.Size(),
			ModTime: fi.ModTime(),
		})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(entries)
}

func thumbHandler(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p := q.Get("path")
	fsPath, ok := resolvePath(p)
	if !ok {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}

	width := clampThumbSize(parseThumbSize(q.Get("w"), 96))
	height := clampThumbSize(parseThumbSize(q.Get("h"), 96))
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(fsPath), "."))

	if ext == "svg" {
		w.Header().Set("Content-Type", "image/svg+xml")
		http.ServeFile(w, r, fsPath)
		return
	}

	file, err := os.Open(fsPath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer file.Close()

	var src image.Image
	switch ext {
	case "jpg", "jpeg":
		src, err = jpeg.Decode(file)
	case "png":
		src, err = png.Decode(file)
	case "gif":
		src, err = gif.Decode(file)
	default:
		http.ServeFile(w, r, fsPath)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnsupportedMediaType)
		return
	}

	bounds := src.Bounds()
	if bounds.Empty() {
		http.Error(w, "empty image", http.StatusUnsupportedMediaType)
		return
	}

	srcW := bounds.Dx()
	srcH := bounds.Dy()
	scale := float64(width) / float64(srcW)
	if hScale := float64(height) / float64(srcH); hScale < scale {
		scale = hScale
	}
	if scale > 1 {
		scale = 1
	}
	outW := maxInt(1, int(float64(srcW)*scale))
	outH := maxInt(1, int(float64(srcH)*scale))
	thumb := resizeNearest(src, outW, outH)

	w.Header().Set("Cache-Control", "public, max-age=3600")
	switch ext {
	case "jpg", "jpeg":
		w.Header().Set("Content-Type", "image/jpeg")
		_ = jpeg.Encode(w, thumb, &jpeg.Options{Quality: 72})
	case "png":
		w.Header().Set("Content-Type", "image/png")
		_ = png.Encode(w, thumb)
	case "gif":
		w.Header().Set("Content-Type", "image/png")
		_ = png.Encode(w, thumb)
	}
}

func uploadHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	path := r.FormValue("path")
	dstDir, ok := resolvePath(path)
	if !ok {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	if err := os.MkdirAll(dstDir, 0755); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	defer file.Close()
	dstPath := filepath.Join(dstDir, header.Filename)
	out, err := os.Create(dstPath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer out.Close()
	if _, err := io.Copy(out, file); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	logEvent(r, "upload", filepath.ToSlash(filepath.Join(path, header.Filename)), header.Size, "")
	w.WriteHeader(http.StatusCreated)
}

func deleteHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req PathRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	fsPath, ok := resolvePath(req.Path)
	if !ok {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	if err := os.RemoveAll(fsPath); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	logEvent(r, "delete", req.Path, 0, "")
	w.WriteHeader(http.StatusNoContent)
}

func renameHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req RenameRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.NewName) == "" || strings.Contains(req.NewName, "/") || strings.Contains(req.NewName, "\\") {
		http.Error(w, "invalid name", http.StatusBadRequest)
		return
	}
	srcPath, ok := resolvePath(req.Path)
	if !ok {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	parent := filepath.Dir(strings.TrimPrefix(req.Path, "/"))
	if parent == "." {
		parent = ""
	}
	dstRel := filepath.ToSlash(filepath.Join(parent, req.NewName))
	dstPath, ok := resolvePath(dstRel)
	if !ok {
		http.Error(w, "invalid target", http.StatusBadRequest)
		return
	}
	if err := os.Rename(srcPath, dstPath); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	logEvent(r, "rename", req.Path, 0, req.NewName)
	w.WriteHeader(http.StatusOK)
}

func mkdirHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req PathRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	fsPath, ok := resolvePath(req.Path)
	if !ok {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	if err := os.MkdirAll(fsPath, 0755); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	logEvent(r, "mkdir", req.Path, 0, "")
	w.WriteHeader(http.StatusCreated)
}

func trackHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req TrackRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	if req.Type == "" || req.Path == "" {
		http.Error(w, "invalid track data", http.StatusBadRequest)
		return
	}
	switch req.Type {
	case "preview", "download", "upload", "delete", "rename", "mkdir":
		logEvent(r, req.Type, req.Path, req.Size, req.Meta)
	default:
		http.Error(w, "invalid type", http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func dashboardHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	fileCount, folderCount, totalBytes, typeStats := scanStorage(rootDir)
	recent := fetchRecentEvents(20)
	topViewed := fetchTopViewed(10)

	resp := DashboardResponse{
		FileCount:   fileCount,
		FolderCount: folderCount,
		TotalBytes:  totalBytes,
		Recent:      recent,
		TopViewed:   topViewed,
		Types:       typeStats,
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func logEvent(r *http.Request, eventType, path string, size int64, meta string) {
	if db == nil {
		return
	}
	client := r.RemoteAddr
	_, _ = db.Exec(
		"INSERT INTO events (ts, type, path, size, meta, client) VALUES (?, ?, ?, ?, ?, ?)",
		time.Now().Unix(),
		eventType,
		path,
		size,
		meta,
		client,
	)
}

func scanStorage(root string) (int64, int64, int64, []DashboardTypeStat) {
	var fileCount int64
	var folderCount int64
	var totalBytes int64
	stats := map[string]*DashboardTypeStat{}
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path != root {
				folderCount += 1
			}
			return nil
		}
		if filepath.Base(path) == ".unsafe0server.db" {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		fileCount += 1
		size := info.Size()
		totalBytes += size
		ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
		if ext == "" {
			ext = "unknown"
		}
		entry, ok := stats[ext]
		if !ok {
			entry = &DashboardTypeStat{Ext: ext}
			stats[ext] = entry
		}
		entry.Count += 1
		entry.Bytes += size
		return nil
	})
	results := make([]DashboardTypeStat, 0, len(stats))
	for _, value := range stats {
		results = append(results, *value)
	}
	sortDashboardTypes(results)
	return fileCount, folderCount, totalBytes, results
}

func sortDashboardTypes(stats []DashboardTypeStat) {
	for i := 0; i < len(stats); i++ {
		for j := i + 1; j < len(stats); j++ {
			if stats[j].Bytes > stats[i].Bytes {
				stats[i], stats[j] = stats[j], stats[i]
			}
		}
	}
}

func fetchRecentEvents(limit int) []DashboardEvent {
	if db == nil {
		return nil
	}
	rows, err := db.Query("SELECT type, path, ts, size FROM events ORDER BY ts DESC LIMIT ?", limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var results []DashboardEvent
	for rows.Next() {
		var evt DashboardEvent
		if err := rows.Scan(&evt.Type, &evt.Path, &evt.TS, &evt.Size); err != nil {
			continue
		}
		results = append(results, evt)
	}
	return results
}

func fetchTopViewed(limit int) []DashboardTop {
	if db == nil {
		return nil
	}
	rows, err := db.Query(`
SELECT path, COUNT(1) as count
FROM events
WHERE type IN ('download', 'preview')
GROUP BY path
ORDER BY count DESC
LIMIT ?
`, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var results []DashboardTop
	for rows.Next() {
		var row DashboardTop
		if err := rows.Scan(&row.Path, &row.Count); err != nil {
			continue
		}
		results = append(results, row)
	}
	return results
}

// resolvePath ensures the requested relative path stays within rootDir
func resolvePath(rel string) (string, bool) {
	// normalize
	rel = strings.TrimPrefix(rel, "/")
	p := filepath.Clean(rel)
	abs := filepath.Join(rootDir, p)
	abs, err := filepath.Abs(abs)
	if err != nil {
		return "", false
	}
	rootAbs, _ := filepath.Abs(rootDir)
	if !strings.HasPrefix(abs, rootAbs) {
		return "", false
	}
	return abs, true
}

func parseThumbSize(value string, fallback int) int {
	if value == "" {
		return fallback
	}
	n, err := strconv.Atoi(value)
	if err != nil {
		return fallback
	}
	return n
}

func clampThumbSize(value int) int {
	if value < 24 {
		return 24
	}
	if value > 256 {
		return 256
	}
	return value
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func resizeNearest(src image.Image, width, height int) *image.RGBA {
	dst := image.NewRGBA(image.Rect(0, 0, width, height))
	bounds := src.Bounds()
	srcW := bounds.Dx()
	srcH := bounds.Dy()
	for y := 0; y < height; y++ {
		sy := bounds.Min.Y + (y*srcH)/height
		for x := 0; x < width; x++ {
			sx := bounds.Min.X + (x*srcW)/width
			dst.Set(x, y, src.At(sx, sy))
		}
	}
	return dst
}
