package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	maxConfigBytes  = 256 << 10
	maxRequestBytes = maxConfigBytes + 64<<10
)

var (
	errUploadNotFound     = errors.New("upload job not found")
	errUploadUnauthorized = errors.New("invalid upload token")
	errUploadExpired      = errors.New("upload job expired")
	errUploadBusy         = errors.New("upload job is being processed")
)

type uploadStatus uint8

const (
	uploadPending uploadStatus = iota
	uploadProcessing
	uploadDelivered
)

type uploadJob struct {
	ID            string
	ChatID        int64
	FileMessageID int
	ExpiresAt     time.Time

	tokenHash [sha256.Size]byte
	status    uploadStatus
	expiry    *time.Timer
}

type uploadRegistry struct {
	mu   sync.Mutex
	jobs map[string]uploadJob
	now  func() time.Time
}

func newUploadRegistry() *uploadRegistry {
	return &uploadRegistry{
		jobs: make(map[string]uploadJob),
		now:  time.Now,
	}
}

func (r *uploadRegistry) create(chatID int64, fileMessageID int, ttl time.Duration) (uploadJob, string, error) {
	jobID, err := randomURLToken(18)
	if err != nil {
		return uploadJob{}, "", err
	}
	token, err := randomURLToken(32)
	if err != nil {
		return uploadJob{}, "", err
	}
	job := uploadJob{
		ID:            jobID,
		ChatID:        chatID,
		FileMessageID: fileMessageID,
		ExpiresAt:     r.now().Add(ttl),
		tokenHash:     sha256.Sum256([]byte(token)),
		status:        uploadPending,
	}

	r.mu.Lock()
	r.pruneExpiredLocked()
	cleanupJobID := job.ID
	expiresAt := job.ExpiresAt
	job.expiry = time.AfterFunc(ttl, func() {
		r.deleteExpired(cleanupJobID, expiresAt)
	})
	r.jobs[job.ID] = job
	r.mu.Unlock()
	return job, token, nil
}

func (r *uploadRegistry) claim(jobID, token string) (uploadJob, bool, error) {
	tokenHash := sha256.Sum256([]byte(token))

	r.mu.Lock()
	defer r.mu.Unlock()
	job, ok := r.jobs[jobID]
	if !ok {
		return uploadJob{}, false, errUploadNotFound
	}
	if subtle.ConstantTimeCompare(tokenHash[:], job.tokenHash[:]) != 1 {
		return uploadJob{}, false, errUploadUnauthorized
	}
	if !r.now().Before(job.ExpiresAt) {
		if job.expiry != nil {
			job.expiry.Stop()
		}
		delete(r.jobs, jobID)
		return uploadJob{}, false, errUploadExpired
	}
	switch job.status {
	case uploadDelivered:
		return job, true, nil
	case uploadProcessing:
		return uploadJob{}, false, errUploadBusy
	default:
		job.status = uploadProcessing
		r.jobs[jobID] = job
		return job, false, nil
	}
}

func (r *uploadRegistry) release(jobID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	job, ok := r.jobs[jobID]
	if ok && job.status == uploadProcessing {
		job.status = uploadPending
		r.jobs[jobID] = job
	}
}

func (r *uploadRegistry) complete(jobID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	job, ok := r.jobs[jobID]
	if ok && job.status == uploadProcessing {
		job.status = uploadDelivered
		r.jobs[jobID] = job
	}
}

func (r *uploadRegistry) delete(jobID string) {
	r.mu.Lock()
	if job, ok := r.jobs[jobID]; ok && job.expiry != nil {
		job.expiry.Stop()
	}
	delete(r.jobs, jobID)
	r.mu.Unlock()
}

func (r *uploadRegistry) deleteExpired(jobID string, expiresAt time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	job, ok := r.jobs[jobID]
	if ok && job.ExpiresAt.Equal(expiresAt) && !r.now().Before(job.ExpiresAt) {
		delete(r.jobs, jobID)
	}
}

func (r *uploadRegistry) pruneExpiredLocked() {
	now := r.now()
	for jobID, job := range r.jobs {
		if !now.Before(job.ExpiresAt) {
			if job.expiry != nil {
				job.expiry.Stop()
			}
			delete(r.jobs, jobID)
		}
	}
}

func randomURLToken(byteCount int) (string, error) {
	bytes := make([]byte, byteCount)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(bytes), nil
}

type uploadHandler struct {
	registry *uploadRegistry
	deliver  func(uploadJob, []byte) error
	onReady  func(uploadJob)
}

func (h *uploadHandler) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if request.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	jobID := strings.TrimPrefix(request.URL.Path, uploadPathPrefix)
	if jobID == "" || strings.Contains(jobID, "/") {
		http.NotFound(w, request)
		return
	}
	token, ok := bearerToken(request.Header.Get("Authorization"))
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	job, alreadyDelivered, err := h.registry.claim(jobID, token)
	if err != nil {
		switch {
		case errors.Is(err, errUploadUnauthorized):
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		case errors.Is(err, errUploadExpired):
			http.Error(w, "upload job expired", http.StatusGone)
		case errors.Is(err, errUploadBusy):
			w.Header().Set("Retry-After", "2")
			http.Error(w, "upload is already being processed", http.StatusServiceUnavailable)
		default:
			http.NotFound(w, request)
		}
		return
	}
	if alreadyDelivered {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	release := true
	defer func() {
		if release {
			h.registry.release(job.ID)
		}
	}()

	request.Body = http.MaxBytesReader(w, request.Body, maxRequestBytes)
	if err := request.ParseMultipartForm(maxConfigBytes); err != nil {
		var maxBytesError *http.MaxBytesError
		if errors.As(err, &maxBytesError) {
			http.Error(w, "request is too large", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "invalid multipart request", http.StatusBadRequest)
		}
		return
	}
	if request.MultipartForm != nil {
		defer request.MultipartForm.RemoveAll()
	}

	file, _, err := request.FormFile("config")
	if err != nil {
		http.Error(w, "missing config file", http.StatusBadRequest)
		return
	}
	defer file.Close()

	contents, err := io.ReadAll(io.LimitReader(file, maxConfigBytes+1))
	if err != nil {
		http.Error(w, "could not read config file", http.StatusBadRequest)
		return
	}
	if len(contents) == 0 {
		http.Error(w, "config file is empty", http.StatusBadRequest)
		return
	}
	if len(contents) > maxConfigBytes {
		http.Error(w, "config file is too large", http.StatusRequestEntityTooLarge)
		return
	}
	if h.deliver == nil {
		http.Error(w, "delivery is unavailable", http.StatusServiceUnavailable)
		return
	}
	if err := h.deliver(job, contents); err != nil {
		http.Error(w, "upstream delivery failed", http.StatusBadGateway)
		return
	}

	h.registry.complete(job.ID)
	release = false
	if h.onReady != nil {
		h.onReady(job)
	}
	w.WriteHeader(http.StatusNoContent)
}

func bearerToken(header string) (string, bool) {
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		return "", false
	}
	token := strings.TrimSpace(strings.TrimPrefix(header, prefix))
	return token, token != ""
}
