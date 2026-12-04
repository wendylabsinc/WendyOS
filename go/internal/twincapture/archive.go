package twincapture

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
)

var segmentName = regexp.MustCompile(`^go2-[0-9]{8}T[0-9]{6}\.[0-9]{9}Z-[0-9]+\.mcap$`)

type segment struct {
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
}

// ReadDir returns timestamped filenames in order, including across restarts.
func (r *Recorder) segments() ([]segment, error) {
	files, err := os.ReadDir(r.dir)
	segments := []segment{}
	if errors.Is(err, fs.ErrNotExist) {
		return segments, nil
	}
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if !f.Type().IsRegular() || !segmentName.MatchString(f.Name()) {
			continue
		}
		info, err := f.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		segments = append(segments, segment{f.Name(), info.Size()})
	}
	return segments, nil
}

func (r *Recorder) prune(limit int64) error {
	files, err := r.segments()
	if err != nil {
		return err
	}
	var total int64
	for i := len(files) - 1; i >= 0; i-- {
		total += files[i].Bytes
		if total > limit || len(files)-i > 512 {
			if err := os.Remove(filepath.Join(r.dir, files[i].Name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

func (r *Recorder) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/robot/captures", func(w http.ResponseWriter, req *http.Request) {
		s, err := r.segments()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(s)
	})
	mux.HandleFunc("GET /v1/robot/captures/{name}", func(w http.ResponseWriter, req *http.Request) {
		name := req.PathValue("name")
		if !segmentName.MatchString(name) {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeFile(w, req, filepath.Join(r.dir, name))
	})
}
