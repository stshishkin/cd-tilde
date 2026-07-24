package main

import (
	"bytes"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestUploadHandlerDeliversOnceAndIsIdempotent(t *testing.T) {
	registry := newUploadRegistry()
	job, token, err := registry.create(123, 456, time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	deliveries := 0
	var delivered []byte
	ready := make(chan uploadJob, 1)
	handler := &uploadHandler{
		registry: registry,
		deliver: func(gotJob uploadJob, contents []byte) error {
			if gotJob.ID != job.ID {
				t.Fatalf("got job %q, want %q", gotJob.ID, job.ID)
			}
			mu.Lock()
			defer mu.Unlock()
			deliveries++
			delivered = append([]byte(nil), contents...)
			return nil
		},
		onReady: func(gotJob uploadJob) {
			ready <- gotJob
		},
	}

	config := []byte("client\nremote 192.0.2.1 1194\n")
	first := performUpload(t, handler, job.ID, token, config)
	if first.Code != http.StatusNoContent {
		t.Fatalf("first upload status = %d, body = %q", first.Code, first.Body.String())
	}
	select {
	case got := <-ready:
		if got.ID != job.ID {
			t.Fatalf("ready job = %q, want %q", got.ID, job.ID)
		}
	default:
		t.Fatal("onReady was not called")
	}

	second := performUpload(t, handler, job.ID, token, config)
	if second.Code != http.StatusNoContent {
		t.Fatalf("retry status = %d, body = %q", second.Code, second.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if deliveries != 1 {
		t.Fatalf("deliveries = %d, want 1", deliveries)
	}
	if !bytes.Equal(delivered, config) {
		t.Fatalf("delivered config = %q, want %q", delivered, config)
	}
}

func TestUploadHandlerRejectsWrongTokenWithoutConsumingJob(t *testing.T) {
	registry := newUploadRegistry()
	job, token, err := registry.create(123, 456, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	deliveries := 0
	handler := &uploadHandler{
		registry: registry,
		deliver: func(uploadJob, []byte) error {
			deliveries++
			return nil
		},
	}

	bad := performUpload(t, handler, job.ID, "wrong-token", []byte("client"))
	if bad.Code != http.StatusUnauthorized {
		t.Fatalf("wrong-token status = %d, want %d", bad.Code, http.StatusUnauthorized)
	}
	good := performUpload(t, handler, job.ID, token, []byte("client"))
	if good.Code != http.StatusNoContent {
		t.Fatalf("valid retry status = %d, body = %q", good.Code, good.Body.String())
	}
	if deliveries != 1 {
		t.Fatalf("deliveries = %d, want 1", deliveries)
	}
}

func TestUploadHandlerReleasesJobAfterDeliveryFailure(t *testing.T) {
	registry := newUploadRegistry()
	job, token, err := registry.create(123, 456, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	attempts := 0
	handler := &uploadHandler{
		registry: registry,
		deliver: func(uploadJob, []byte) error {
			attempts++
			if attempts == 1 {
				return errors.New("temporary Telegram error")
			}
			return nil
		},
	}

	first := performUpload(t, handler, job.ID, token, []byte("client"))
	if first.Code != http.StatusBadGateway {
		t.Fatalf("failed delivery status = %d, want %d", first.Code, http.StatusBadGateway)
	}
	second := performUpload(t, handler, job.ID, token, []byte("client"))
	if second.Code != http.StatusNoContent {
		t.Fatalf("retry status = %d, body = %q", second.Code, second.Body.String())
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
}

func TestUploadHandlerRejectsOversizedConfigAndAllowsRetry(t *testing.T) {
	registry := newUploadRegistry()
	job, token, err := registry.create(123, 456, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	deliveries := 0
	handler := &uploadHandler{
		registry: registry,
		deliver: func(uploadJob, []byte) error {
			deliveries++
			return nil
		},
	}

	oversized := bytes.Repeat([]byte("x"), maxConfigBytes+1)
	tooLarge := performUpload(t, handler, job.ID, token, oversized)
	if tooLarge.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status = %d, body = %q", tooLarge.Code, tooLarge.Body.String())
	}
	valid := performUpload(t, handler, job.ID, token, []byte("client"))
	if valid.Code != http.StatusNoContent {
		t.Fatalf("valid retry status = %d, body = %q", valid.Code, valid.Body.String())
	}
	if deliveries != 1 {
		t.Fatalf("deliveries = %d, want 1", deliveries)
	}
}

func TestUploadHandlerExpiresJobs(t *testing.T) {
	registry := newUploadRegistry()
	now := time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)
	registry.now = func() time.Time { return now }
	job, token, err := registry.create(123, 456, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)

	handler := &uploadHandler{
		registry: registry,
		deliver: func(uploadJob, []byte) error {
			t.Fatal("expired job was delivered")
			return nil
		},
	}
	response := performUpload(t, handler, job.ID, token, []byte("client"))
	if response.Code != http.StatusGone {
		t.Fatalf("expired status = %d, want %d", response.Code, http.StatusGone)
	}
}

func TestUploadHandlerAllowsOnlyOneConcurrentDelivery(t *testing.T) {
	registry := newUploadRegistry()
	job, token, err := registry.create(123, 456, time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	deliveries := 0
	handler := &uploadHandler{
		registry: registry,
		deliver: func(uploadJob, []byte) error {
			mu.Lock()
			deliveries++
			mu.Unlock()
			time.Sleep(10 * time.Millisecond)
			return nil
		},
	}

	const requestCount = 20
	requests := make([]*http.Request, requestCount)
	responses := make([]*httptest.ResponseRecorder, requestCount)
	for index := range requests {
		requests[index] = newUploadRequest(t, job.ID, token, []byte("client"))
		responses[index] = httptest.NewRecorder()
	}

	var wait sync.WaitGroup
	wait.Add(requestCount)
	for index := range requests {
		go func(index int) {
			defer wait.Done()
			handler.ServeHTTP(responses[index], requests[index])
		}(index)
	}
	wait.Wait()

	for index, response := range responses {
		if response.Code != http.StatusNoContent && response.Code != http.StatusServiceUnavailable {
			t.Fatalf("response %d status = %d, body = %q", index, response.Code, response.Body.String())
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if deliveries != 1 {
		t.Fatalf("deliveries = %d, want 1", deliveries)
	}
}

func TestUploadRegistryRemovesExpiredJobsWithoutNewTraffic(t *testing.T) {
	registry := newUploadRegistry()
	job, _, err := registry.create(123, 456, 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}

	time.Sleep(50 * time.Millisecond)
	registry.mu.Lock()
	_, exists := registry.jobs[job.ID]
	registry.mu.Unlock()
	if exists {
		t.Fatal("expired job was retained in memory")
	}
}

func TestLoadConfigReturnsOpenError(t *testing.T) {
	if _, err := loadConfig("does-not-exist.json"); err == nil {
		t.Fatal("loadConfig returned nil error for a missing file")
	}
}

func TestEnvironmentWithOverrides(t *testing.T) {
	got := environmentWithOverrides(
		[]string{"PATH=/bin", "TF_VAR_relay_token=stale", "UNCHANGED=yes"},
		[]string{"TF_VAR_relay_token=fresh", "TF_VAR_relay_upload_url=https://example.test/job"},
	)
	want := []string{
		"PATH=/bin",
		"UNCHANGED=yes",
		"TF_VAR_relay_token=fresh",
		"TF_VAR_relay_upload_url=https://example.test/job",
	}
	if len(got) != len(want) {
		t.Fatalf("environment length = %d, want %d: %#v", len(got), len(want), got)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("environment[%d] = %q, want %q", index, got[index], want[index])
		}
	}
}

func performUpload(
	t *testing.T,
	handler http.Handler,
	jobID string,
	token string,
	contents []byte,
) *httptest.ResponseRecorder {
	t.Helper()
	request := newUploadRequest(t, jobID, token, contents)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func newUploadRequest(
	t *testing.T,
	jobID string,
	token string,
	contents []byte,
) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("config", "client.ovpn")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(contents); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodPost, uploadPathPrefix+jobID, &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("Authorization", "Bearer "+token)
	return request
}
