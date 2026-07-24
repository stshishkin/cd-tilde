package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

type fakeTelegram struct {
	mu       sync.Mutex
	nextID   int
	requests []tgbotapi.Chattable
}

func (f *fakeTelegram) Send(request tgbotapi.Chattable) (tgbotapi.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	f.requests = append(f.requests, request)
	return tgbotapi.Message{MessageID: f.nextID}, nil
}

func TestVPNLifecycleFromApplyThroughUploadAndDestroy(t *testing.T) {
	telegram := &fakeTelegram{}
	app := newApplication(telegram, 1, "https://bot.example:8443", t.TempDir())
	applyCall := make(chan []string, 1)
	destroyCall := make(chan struct{}, 1)
	app.terraform = func(
		ctx context.Context,
		chatID int64,
		messageID int,
		args []string,
		environment []string,
	) (int, error) {
		switch args[0] {
		case "apply":
			applyCall <- append([]string(nil), environment...)
		case "destroy":
			destroyCall <- struct{}{}
		default:
			t.Errorf("unexpected Terraform command: %#v", args)
		}
		return 1, nil
	}

	const chatID = int64(123)
	if !app.beginProvisioning(chatID, time.Hour) {
		t.Fatal("first provisioning request was rejected")
	}
	if app.beginProvisioning(chatID, time.Hour) {
		t.Fatal("duplicate provisioning request was accepted")
	}

	var terraformEnvironment []string
	select {
	case terraformEnvironment = <-applyCall:
	case <-time.After(time.Second):
		t.Fatal("Terraform apply was not called")
	}
	relayURL := environmentValue(t, terraformEnvironment, "TF_VAR_relay_upload_url")
	token := environmentValue(t, terraformEnvironment, "TF_VAR_relay_token")
	jobID := strings.TrimPrefix(relayURL, "https://bot.example:8443"+uploadPathPrefix)
	if jobID == relayURL || jobID == "" {
		t.Fatalf("invalid relay URL %q", relayURL)
	}

	response := performUpload(t, app.uploadHandler(), jobID, token, []byte("client\nremote 192.0.2.1 1194\n"))
	if response.Code != 204 {
		t.Fatalf("upload status = %d, body = %q", response.Code, response.Body.String())
	}
	waitForSessionPhase(t, app, chatID, phaseActive)

	if !app.requestDestroy(chatID) {
		t.Fatal("destroy request was rejected")
	}
	select {
	case <-destroyCall:
	case <-time.After(time.Second):
		t.Fatal("Terraform destroy was not called")
	}
	waitForNoSession(t, app, chatID)

	app.uploads.mu.Lock()
	_, uploadRetained := app.uploads.jobs[jobID]
	app.uploads.mu.Unlock()
	if uploadRetained {
		t.Fatal("upload job was retained after destroy")
	}
}

func TestDestroyWaitsForCanceledApply(t *testing.T) {
	telegram := &fakeTelegram{}
	app := newApplication(telegram, 1, "https://bot.example:8443", t.TempDir())
	applyStarted := make(chan struct{})
	applyExited := make(chan struct{})
	destroyCalled := make(chan error, 1)
	app.terraform = func(
		ctx context.Context,
		chatID int64,
		messageID int,
		args []string,
		environment []string,
	) (int, error) {
		if args[0] == "apply" {
			close(applyStarted)
			<-ctx.Done()
			close(applyExited)
			return 0, ctx.Err()
		}
		select {
		case <-applyExited:
			destroyCalled <- nil
		default:
			destroyCalled <- errors.New("destroy started before apply exited")
		}
		return 1, nil
	}

	const chatID = int64(456)
	if !app.beginProvisioning(chatID, time.Hour) {
		t.Fatal("provisioning request was rejected")
	}
	select {
	case <-applyStarted:
	case <-time.After(time.Second):
		t.Fatal("Terraform apply was not called")
	}
	if !app.requestDestroy(chatID) {
		t.Fatal("destroy request was rejected")
	}
	select {
	case err := <-destroyCalled:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Terraform destroy was not called")
	}
	waitForNoSession(t, app, chatID)
}

func TestDestroyRecoversSessionFromTerraformState(t *testing.T) {
	terraformDir := t.TempDir()
	const chatID = int64(789)
	statePath := filepath.Join(terraformDir, "789.tfstate")
	backupPath := statePath + ".backup"
	for _, path := range []string{statePath, backupPath} {
		if err := os.WriteFile(path, []byte(`{"resources":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	telegram := &fakeTelegram{}
	app := newApplication(telegram, 1, "https://bot.example:8443", terraformDir)
	destroyCalled := make(chan struct{}, 1)
	app.terraform = func(
		ctx context.Context,
		chatID int64,
		messageID int,
		args []string,
		environment []string,
	) (int, error) {
		if args[0] != "destroy" {
			t.Errorf("unexpected Terraform command: %#v", args)
		}
		destroyCalled <- struct{}{}
		return 1, nil
	}

	if !app.requestDestroy(chatID) {
		t.Fatal("destroy did not recover from Terraform state")
	}
	select {
	case <-destroyCalled:
	case <-time.After(time.Second):
		t.Fatal("Terraform destroy was not called")
	}
	waitForNoSession(t, app, chatID)
	for _, path := range []string{statePath, backupPath} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("state file %s was not removed: %v", path, err)
		}
	}
}

func TestProvisioningRejectsOrphanedTerraformState(t *testing.T) {
	terraformDir := t.TempDir()
	const chatID = int64(987)
	if err := os.WriteFile(
		filepath.Join(terraformDir, "987.tfstate"),
		[]byte(`{"resources":[]}`),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	app := newApplication(&fakeTelegram{}, 1, "https://bot.example:8443", terraformDir)
	if app.beginProvisioning(chatID, time.Hour) {
		t.Fatal("provisioning was accepted despite an orphaned Terraform state")
	}
}

func environmentValue(t *testing.T, environment []string, key string) string {
	t.Helper()
	prefix := key + "="
	for _, entry := range environment {
		if strings.HasPrefix(entry, prefix) {
			return strings.TrimPrefix(entry, prefix)
		}
	}
	t.Fatalf("%s is missing from environment: %#v", key, environment)
	return ""
}

func waitForSessionPhase(t *testing.T, app *application, chatID int64, phase sessionPhase) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		app.mu.Lock()
		session, exists := app.sessions[chatID]
		matches := exists && session.phase == phase
		app.mu.Unlock()
		if matches {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("chat %s did not reach phase %d", strconv.FormatInt(chatID, 10), phase)
}

func waitForNoSession(t *testing.T, app *application, chatID int64) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		app.mu.Lock()
		_, exists := app.sessions[chatID]
		app.mu.Unlock()
		if !exists {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("chat %d session was not removed", chatID)
}
