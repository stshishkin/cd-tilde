package main

import (
	"context"
	"sync"
	"testing"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

type editRecord struct {
	chatID int64
	text   string
}

type controlledEditTelegram struct {
	blockChat int64
	started   chan struct{}
	release   chan struct{}
	sent      chan editRecord

	mu          sync.Mutex
	blockedOnce bool
}

type blockingAllTelegram struct {
	started chan int64
	release chan struct{}
}

func (f *controlledEditTelegram) Send(request tgbotapi.Chattable) (tgbotapi.Message, error) {
	edit, ok := request.(tgbotapi.EditMessageTextConfig)
	if !ok {
		return tgbotapi.Message{}, nil
	}

	shouldBlock := false
	f.mu.Lock()
	if edit.ChatID == f.blockChat && !f.blockedOnce {
		f.blockedOnce = true
		shouldBlock = true
		close(f.started)
	}
	f.mu.Unlock()
	if shouldBlock {
		<-f.release
	}
	f.sent <- editRecord{chatID: edit.ChatID, text: edit.Text}
	return tgbotapi.Message{}, nil
}

func (f *blockingAllTelegram) Send(request tgbotapi.Chattable) (tgbotapi.Message, error) {
	edit, ok := request.(tgbotapi.EditMessageTextConfig)
	if !ok {
		return tgbotapi.Message{}, nil
	}
	f.started <- edit.ChatID
	<-f.release
	return tgbotapi.Message{}, nil
}

func TestMessageEditorsCoalescePerUserWithoutCrossUserBlocking(t *testing.T) {
	telegram := &controlledEditTelegram{
		blockChat: 1,
		started:   make(chan struct{}),
		release:   make(chan struct{}),
		sent:      make(chan editRecord, 8),
	}
	app := &application{
		bot:       telegram,
		editSlots: make(chan struct{}, maxConcurrentEdits),
	}
	firstContext, cancelFirst := context.WithCancel(context.Background())
	secondContext, cancelSecond := context.WithCancel(context.Background())
	first := app.newMessageEditor(firstContext, 1, 11, "first user")
	second := app.newMessageEditor(secondContext, 2, 22, "second user")

	first.Update("first")
	select {
	case <-telegram.started:
	case <-time.After(time.Second):
		t.Fatal("first user's edit did not start")
	}

	updated := make(chan struct{})
	go func() {
		first.Update("stale")
		first.Update("latest")
		close(updated)
	}()
	select {
	case <-updated:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("publishing was blocked by an in-flight Telegram request")
	}

	second.Update("independent")
	record := receiveEdit(t, telegram.sent)
	if record.chatID != 2 || record.text != "independent" {
		t.Fatalf("second user's edit = %#v", record)
	}

	close(telegram.release)
	firstSent := receiveEdit(t, telegram.sent)
	latestSent := receiveEdit(t, telegram.sent)
	if firstSent.chatID != 1 || firstSent.text != "first" {
		t.Fatalf("first delivered edit = %#v", firstSent)
	}
	if latestSent.chatID != 1 || latestSent.text != "latest" {
		t.Fatalf("coalesced edit = %#v, want latest", latestSent)
	}

	select {
	case unexpected := <-telegram.sent:
		t.Fatalf("stale edit was delivered: %#v", unexpected)
	case <-time.After(20 * time.Millisecond):
	}

	cancelFirst()
	cancelSecond()
	waitForEditor(t, first)
	waitForEditor(t, second)
}

func TestMessageEditorsBoundConcurrentTelegramRequests(t *testing.T) {
	const userCount = maxConcurrentEdits + 4
	telegram := &blockingAllTelegram{
		started: make(chan int64, userCount),
		release: make(chan struct{}),
	}
	app := &application{
		bot:       telegram,
		editSlots: make(chan struct{}, maxConcurrentEdits),
	}
	cancels := make([]context.CancelFunc, 0, userCount)
	editors := make([]*messageEditor, 0, userCount)
	for user := 1; user <= userCount; user++ {
		ctx, cancel := context.WithCancel(context.Background())
		editor := app.newMessageEditor(ctx, int64(user), user, "bounded")
		cancels = append(cancels, cancel)
		editors = append(editors, editor)
		editor.Update("update")
	}

	for index := 0; index < maxConcurrentEdits; index++ {
		select {
		case <-telegram.started:
		case <-time.After(time.Second):
			t.Fatal("expected edit request did not start")
		}
	}
	select {
	case chatID := <-telegram.started:
		t.Fatalf("request for chat %d exceeded concurrency bound", chatID)
	case <-time.After(20 * time.Millisecond):
	}

	close(telegram.release)
	for index := maxConcurrentEdits; index < userCount; index++ {
		select {
		case <-telegram.started:
		case <-time.After(time.Second):
			t.Fatal("queued user's edit did not start after a slot was released")
		}
	}
	for _, cancel := range cancels {
		cancel()
	}
	for _, editor := range editors {
		waitForEditor(t, editor)
	}
}

func TestTelegramRetryDelay(t *testing.T) {
	err := &tgbotapi.Error{
		ResponseParameters: tgbotapi.ResponseParameters{RetryAfter: 3},
	}
	if got := telegramRetryDelay(err); got != 3*time.Second {
		t.Fatalf("retry delay = %s, want 3s", got)
	}
}

func TestOperationProgressTextShowsClockAndRolls(t *testing.T) {
	tests := []struct {
		rolls int64
		want  string
	}{
		{rolls: 1, want: "Please wait while kitty is unrolling. 🕐 1 rolls"},
		{rolls: 2, want: "Please wait while kitty is unrolling. 🕑 2 rolls"},
	}
	for _, test := range tests {
		if got := operationProgressText("unrolling", test.rolls); got != test.want {
			t.Fatalf("progress text = %q, want %q", got, test.want)
		}
	}
}

func receiveEdit(t *testing.T, edits <-chan editRecord) editRecord {
	t.Helper()
	select {
	case edit := <-edits:
		return edit
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for message edit")
		return editRecord{}
	}
}

func waitForEditor(t *testing.T, editor *messageEditor) {
	t.Helper()
	select {
	case <-editor.Done():
	case <-time.After(time.Second):
		t.Fatal("message editor did not stop")
	}
}
