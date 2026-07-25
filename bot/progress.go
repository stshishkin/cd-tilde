package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

type messageEditor struct {
	app       *application
	ctx       context.Context
	chatID    int64
	messageID int
	label     string
	wake      chan struct{}
	done      chan struct{}

	mu      sync.Mutex
	latest  string
	pending bool
}

func (a *application) newMessageEditor(
	ctx context.Context,
	chatID int64,
	messageID int,
	label string,
) *messageEditor {
	editor := &messageEditor{
		app:       a,
		ctx:       ctx,
		chatID:    chatID,
		messageID: messageID,
		label:     label,
		wake:      make(chan struct{}, 1),
		done:      make(chan struct{}),
	}
	go editor.run()
	return editor
}

func (e *messageEditor) Update(text string) {
	if e.messageID == 0 {
		return
	}
	select {
	case <-e.ctx.Done():
		return
	default:
	}

	e.mu.Lock()
	e.latest = text
	e.pending = true
	e.mu.Unlock()
	e.signal()
}

func (e *messageEditor) Done() <-chan struct{} {
	return e.done
}

func (e *messageEditor) run() {
	defer close(e.done)
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-e.wake:
		}

		text, ok := e.takeLatest()
		if !ok {
			continue
		}
		sentText, err := e.send(text)
		if err != nil {
			if e.ctx.Err() != nil {
				return
			}
			log.Printf("update %s for chat %d: %v", e.label, e.chatID, err)
			if retry := telegramRetryDelay(err); retry > 0 {
				e.requeueUnlessNewer(sentText)
				if !waitContext(e.ctx, retry) {
					return
				}
			}
		}
	}
}

func (e *messageEditor) takeLatest() (string, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.pending {
		return "", false
	}
	text := e.latest
	e.pending = false
	return text, true
}

func (e *messageEditor) requeueUnlessNewer(text string) {
	e.mu.Lock()
	if !e.pending {
		e.latest = text
		e.pending = true
	}
	e.mu.Unlock()
	e.signal()
}

func (e *messageEditor) replaceWithPending(fallback string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.pending {
		return fallback
	}
	text := e.latest
	e.pending = false
	return text
}

func (e *messageEditor) signal() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

func (e *messageEditor) send(text string) (string, error) {
	if slots := e.app.editSlots; slots != nil {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		case <-e.ctx.Done():
			return text, e.ctx.Err()
		}
	}
	text = e.replaceWithPending(text)
	select {
	case <-e.ctx.Done():
		return text, e.ctx.Err()
	default:
	}
	_, err := e.app.bot.Send(tgbotapi.NewEditMessageText(e.chatID, e.messageID, text))
	return text, err
}

func (a *application) updateOperationProgress(
	ctx context.Context,
	chatID int64,
	messageID int,
	action string,
	label string,
) {
	editor := a.newMessageEditor(ctx, chatID, messageID, label)
	interval := a.progressEvery
	if interval <= 0 {
		interval = progressInterval
	}
	startedAt := time.Now()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			rolls := int64(now.Sub(startedAt)/time.Second) + 1
			editor.Update(operationProgressText(action, rolls))
		}
	}
}

func operationProgressText(action string, rolls int64) string {
	if rolls < 1 {
		rolls = 1
	}
	return fmt.Sprintf(
		"Please wait while kitty is %s. %s %d rolls",
		action,
		clocks[rolls%int64(len(clocks))],
		rolls,
	)
}

func telegramRetryDelay(err error) time.Duration {
	var telegramError *tgbotapi.Error
	if errors.As(err, &telegramError) && telegramError.RetryAfter > 0 {
		return time.Duration(telegramError.RetryAfter) * time.Second
	}
	return 0
}

func waitContext(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
