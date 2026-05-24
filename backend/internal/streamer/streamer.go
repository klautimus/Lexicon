package streamer

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

// allowedMIMETypes is the whitelist of permitted Content-Type values for streaming.
// BUG-BUILD-13: MIME types from the DB must be validated to prevent content-type confusion.
var allowedMIMETypes = map[string]bool{
	"audio/mpeg":       true,
	"audio/mp3":        true,
	"audio/flac":       true,
	"audio/x-flac":     true,
	"audio/ogg":        true,
	"audio/x-ogg":      true,
	"audio/opus":       true,
	"audio/aac":        true,
	"audio/mp4":        true,
	"audio/x-m4a":      true,
	"audio/wav":        true,
	"audio/x-wav":      true,
	"audio/webm":       true,
	"audio/x-ms-wma":   true,
	"audio/aiff":       true,
	"audio/x-aiff":     true,
	"image/jpeg":       true,
	"image/png":        true,
	"image/gif":        true,
	"image/webp":       true,
	"image/bmp":        true,
	"application/octet-stream": true,
}

func isValidMIME(mime string) bool {
	return allowedMIMETypes[strings.ToLower(strings.TrimSpace(mime))]
}

type Streamer struct {
	db        *sql.DB
	roots     []string
	ffmpegBin string // path to ffmpeg binary for on-the-fly transcoding (empty = disabled)
}

func New(db *sql.DB, mediaRoots string) *Streamer {
	return NewWithFFmpeg(db, mediaRoots, "")
}

func NewWithFFmpeg(db *sql.DB, mediaRoots, ffmpegBin string) *Streamer {
	var roots []string
	for _, r := range strings.Split(mediaRoots, ";") {
		if r = strings.TrimSpace(r); r != "" {
			roots = append(roots, filepath.Clean(r))
		}
	}
	return &Streamer{db: db, roots: roots, ffmpegBin: ffmpegBin}
}

func (s *Streamer) Mount(r chi.Router) {
	r.Get("/api/stream/{id}", s.stream)
}

func (s *Streamer) stream(w http.ResponseWriter, r *http.Request) {
	if r.Method == "OPTIONS" {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Range, Accept-Encoding")
		w.Header().Set("Access-Control-Expose-Headers", "Content-Length, Content-Range")
		w.WriteHeader(http.StatusOK)
		return
	}
	// BUG-BUILD-14: Return 400 for invalid track IDs
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id <= 0 {
		log.Printf("[stream] invalid track ID: %q", idStr)
		http.Error(w, `{"error":"invalid track ID"}`, http.StatusBadRequest)
		return
	}
	var (
		path string
		mime string
	)
	if err := s.db.QueryRowContext(r.Context(), `SELECT path, IFNULL(mime,'application/octet-stream') FROM tracks WHERE id=?`, id).Scan(&path, &mime); err != nil {
		log.Printf("[stream] stream track %d: lookup: %v", id, err)
		http.Error(w, "not found", 404)
		return
	}

	// BUG-BUILD-13: Validate MIME type against whitelist
	if !isValidMIME(mime) {
		log.Printf("[stream] track %d: disallowed MIME type %q, falling back to application/octet-stream", id, mime)
		mime = "application/octet-stream"
	}

	// Path traversal guard: resolve symlinks and verify path is within allowed roots
	if len(s.roots) > 0 {
		resolved, err := ValidatePath(path, s.roots)
		if err != nil {
			log.Printf("[stream] stream track %d: %v", id, err)
			http.Error(w, "forbidden", 403)
			return
		}
		// Use the resolved (symlink-expanded) path for the actual file open
		path = resolved
	}

	// Handle on-the-fly transcoding (e.g., ?format=mp3 for Safari/iOS FLAC/OGG fallback)
	if r.URL.Query().Get("format") != "" && s.ffmpegBin != "" {
		s.transcode(w, r, id, path, r.URL.Query().Get("format"))
		return
	}

	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			log.Printf("[stream] stream track %d: file not found: %s", id, path)
			http.Error(w, "file not found", 404)
		} else {
			log.Printf("[stream] stream track %d: open %s: %v", id, path, err)
			http.Error(w, "open", 500)
		}
		return
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		log.Printf("[stream] stream track %d: stat %s: %v", id, path, err)
		http.Error(w, "stat", 500)
		return
	}
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Range, Accept-Encoding")
	w.Header().Set("Access-Control-Expose-Headers", "Content-Length, Content-Range")
	w.Header().Set("Content-Type", mime)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	http.ServeContent(w, r, stat.Name(), stat.ModTime(), f)
}

// transcode runs ffmpeg to convert the audio file on-the-fly and streams the
// output to the client. This enables Safari/iOS playback of formats that those
// browsers don't support natively (FLAC, OGG) by transcoding to MP3.
func (s *Streamer) transcode(w http.ResponseWriter, r *http.Request, id int64, inputPath, format string) {
	var outCodec, outFormat, contentType string
	switch format {
	case "mp3":
		outCodec = "libmp3lame"
		outFormat = "mp3"
		contentType = "audio/mpeg"
	case "ogg":
		outCodec = "libvorbis"
		outFormat = "ogg"
		contentType = "audio/ogg"
	case "aac", "m4a":
		outCodec = "aac"
		outFormat = "adts"
		contentType = "audio/aac"
	default:
		log.Printf("[stream] track %d: unsupported transcode format %q", id, format)
		http.Error(w, `{"error":"unsupported format"}`, http.StatusBadRequest)
		return
	}

	// Use configured ffmpeg binary, or fall back to PATH
	ffmpegBin := s.ffmpegBin
	if ffmpegBin == "" {
		ffmpegBin = "ffmpeg"
	}

	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, ffmpegBin,
		"-i", inputPath,
		"-f", outFormat,
		"-acodec", outCodec,
		"-ab", "320k",
		"-",
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		log.Printf("[stream] track %d: stdout pipe: %v", id, err)
		http.Error(w, "transcode error", 500)
		return
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		log.Printf("[stream] track %d: start ffmpeg: %v", id, err)
		http.Error(w, "transcode error", 500)
		return
	}

	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Range, Accept-Encoding")
	w.Header().Set("Access-Control-Expose-Headers", "Content-Length, Content-Range")
	w.Header().Set("Content-Type", contentType)
	// Transcoded output is a live stream — no Content-Length, no byte-range support.
	// The browser must handle this as a progressive download.
	w.Header().Set("Cache-Control", "no-cache")

	// Stream ffmpeg stdout to the HTTP response
	written, err := io.Copy(w, stdout)
	if err != nil {
		log.Printf("[stream] track %d: copy %d bytes: %v", id, written, err)
	}

	// Wait for ffmpeg to finish and log any errors
	if err := cmd.Wait(); err != nil {
		log.Printf("[stream] track %d: ffmpeg stderr: %s", id, stderr.String())
	}
}
