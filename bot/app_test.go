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

func TestVPNLifecycleFromApplyThroughSSHPullAndDestroy(t *testing.T) {
	telegram := &fakeTelegram{}
	app := newApplication(telegram, 1, t.TempDir(), "/tmp/test-key")
	applyCall := make(chan struct{}, 1)
	pullCall := make(chan int64, 1)
	destroyCall := make(chan struct{}, 1)
	destroyRelease := make(chan struct{})
	var destroyReleaseOnce sync.Once
	releaseDestroy := func() {
		destroyReleaseOnce.Do(func() { close(destroyRelease) })
	}
	t.Cleanup(releaseDestroy)
	app.progressEvery = 5 * time.Millisecond
	app.terraform = func(
		ctx context.Context,
		chatID int64,
		messageID int,
		args []string,
	) (int, error) {
		switch args[0] {
		case "apply":
			applyCall <- struct{}{}
		case "destroy":
			destroyCall <- struct{}{}
			<-destroyRelease
		default:
			t.Errorf("unexpected Terraform command: %#v", args)
		}
		return 1, nil
	}
	app.pullConfig = func(ctx context.Context, chatID int64) ([]byte, error) {
		pullCall <- chatID
		return []byte("client\nremote 192.0.2.1 1194\n"), nil
	}

	const chatID = int64(123)
	if !app.beginProvisioning(chatID, time.Hour) {
		t.Fatal("first provisioning request was rejected")
	}
	if app.beginProvisioning(chatID, time.Hour) {
		t.Fatal("duplicate provisioning request was accepted")
	}

	select {
	case <-applyCall:
	case <-time.After(time.Second):
		t.Fatal("Terraform apply was not called")
	}
	select {
	case gotChatID := <-pullCall:
		if gotChatID != chatID {
			t.Fatalf("pull chat ID = %d, want %d", gotChatID, chatID)
		}
	case <-time.After(time.Second):
		t.Fatal("SSH pull was not called")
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
	waitForEditedText(t, telegram, "kitty is unrolling")
	releaseDestroy()
	waitForNoSession(t, app, chatID)
}

func TestDestroyWaitsForCanceledApply(t *testing.T) {
	telegram := &fakeTelegram{}
	app := newApplication(telegram, 1, t.TempDir(), "/tmp/test-key")
	applyStarted := make(chan struct{})
	applyExited := make(chan struct{})
	destroyCalled := make(chan error, 1)
	app.terraform = func(
		ctx context.Context,
		chatID int64,
		messageID int,
		args []string,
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

func TestSSHPullFailureTriggersCleanup(t *testing.T) {
	telegram := &fakeTelegram{}
	app := newApplication(telegram, 1, t.TempDir(), "/tmp/test-key")
	destroyCalled := make(chan struct{}, 1)
	app.terraform = func(
		ctx context.Context,
		chatID int64,
		messageID int,
		args []string,
	) (int, error) {
		if args[0] == "destroy" {
			destroyCalled <- struct{}{}
		}
		return 1, nil
	}
	app.pullConfig = func(context.Context, int64) ([]byte, error) {
		return nil, errors.New("SSH unavailable")
	}

	const chatID = int64(654)
	if !app.beginProvisioning(chatID, time.Hour) {
		t.Fatal("provisioning request was rejected")
	}
	select {
	case <-destroyCalled:
	case <-time.After(time.Second):
		t.Fatal("Terraform destroy was not called after SSH pull failure")
	}
	waitForNoSession(t, app, chatID)
}

func TestDestroyRecoversSessionFromTerraformState(t *testing.T) {
	terraformDir := t.TempDir()
	const chatID = int64(789)
	statePath := filepath.Join(terraformDir, "789.tfstate")
	backupPath := statePath + ".backup"
	knownHostsPath := filepath.Join(terraformDir, ".789.known_hosts")
	for _, path := range []string{statePath, backupPath, knownHostsPath} {
		if err := os.WriteFile(path, []byte(`{"resources":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	telegram := &fakeTelegram{}
	app := newApplication(telegram, 1, terraformDir, "/tmp/test-key")
	destroyCalled := make(chan struct{}, 1)
	app.terraform = func(
		ctx context.Context,
		chatID int64,
		messageID int,
		args []string,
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
	for _, path := range []string{statePath, backupPath, knownHostsPath} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("generated file %s was not removed: %v", path, err)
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

	app := newApplication(&fakeTelegram{}, 1, terraformDir, "/tmp/test-key")
	if app.beginProvisioning(chatID, time.Hour) {
		t.Fatal("provisioning was accepted despite an orphaned Terraform state")
	}
}

func TestLoadConfigReturnsOpenError(t *testing.T) {
	if _, err := loadConfig("does-not-exist.json"); err == nil {
		t.Fatal("loadConfig returned nil error for a missing file")
	}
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

func waitForEditedText(t *testing.T, telegram *fakeTelegram, fragment string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		telegram.mu.Lock()
		for _, request := range telegram.requests {
			edit, ok := request.(tgbotapi.EditMessageTextConfig)
			if ok && strings.Contains(edit.Text, fragment) {
				telegram.mu.Unlock()
				return
			}
		}
		telegram.mu.Unlock()
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("no edited message contained %q", fragment)
}
