// Copyright © 2022 Stepan Shishkin. All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

const (
	defaultVPNDuration = 10 * time.Minute
	provisionTimeout   = 20 * time.Minute
	destroyTimeout     = 15 * time.Minute
	uploadJobTTL       = 15 * time.Minute
	uploadGracePeriod  = 45 * time.Second
	progressInterval   = 5 * time.Second
	countdownInterval  = 10 * time.Second
	uploadPathPrefix   = "/internal/v1/vpn-ready/"
)

var clocks = [...]string{"🕛", "🕐", "🕑", "🕒", "🕓", "🕔", "🕕", "🕖", "🕗", "🕘", "🕙", "🕚"}

type telegramSender interface {
	Send(tgbotapi.Chattable) (tgbotapi.Message, error)
}

type sessionPhase uint8

const (
	phaseProvisioning sessionPhase = iota + 1
	phaseActive
	phaseDestroying
	phaseDestroyFailed
)

type vpnSession struct {
	phase              sessionPhase
	duration           time.Duration
	jobID              string
	progressMessageID  int
	fileMessageID      int
	countdownMessageID int
	applyDone          bool
	uploadDone         bool
	provisionCancel    context.CancelFunc
	provisionDone      chan struct{}
	countdownCancel    context.CancelFunc
	readyTimer         *time.Timer
}

type application struct {
	bot          telegramSender
	ownerID      int64
	relayBaseURL string
	terraformDir string
	uploads      *uploadRegistry
	terraform    terraformRunner

	mu       sync.Mutex
	sessions map[int64]*vpnSession
}

type terraformRunner func(
	context.Context,
	int64,
	int,
	[]string,
	[]string,
) (int, error)

func newApplication(bot telegramSender, ownerID int64, relayBaseURL, terraformDir string) *application {
	app := &application{
		bot:          bot,
		ownerID:      ownerID,
		relayBaseURL: strings.TrimRight(relayBaseURL, "/"),
		terraformDir: terraformDir,
		uploads:      newUploadRegistry(),
		sessions:     make(map[int64]*vpnSession),
	}
	app.terraform = app.runTerraform
	return app
}

func loadConfig(path string) (map[string]int, error) {
	configFile, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer configFile.Close()

	var config map[string]int
	decoder := json.NewDecoder(configFile)
	if err := decoder.Decode(&config); err != nil {
		return nil, err
	}
	return config, nil
}

func (a *application) uploadHandler() http.Handler {
	return &uploadHandler{
		registry: a.uploads,
		deliver:  a.deliverConfig,
		onReady:  a.markUploadDone,
	}
}

func (a *application) deliverConfig(job uploadJob, contents []byte) error {
	media := tgbotapi.NewInputMediaDocument(tgbotapi.FileBytes{
		Name:  "client.ovpn",
		Bytes: contents,
	})
	edit := tgbotapi.EditMessageMediaConfig{
		BaseEdit: tgbotapi.BaseEdit{
			ChatID:    job.ChatID,
			MessageID: job.FileMessageID,
		},
		Media: media,
	}
	_, err := a.bot.Send(edit)
	return err
}

func (a *application) handleMessage(message *tgbotapi.Message) {
	config, err := loadConfig("config.json")
	if err != nil {
		log.Printf("load config: %v", err)
		a.sendText(message.Chat.ID, "Bot configuration is temporarily unavailable.")
		return
	}

	seconds, allowed := config[strconv.FormatInt(message.Chat.ID, 10)]
	command := messageCommand(message.Text)
	if !allowed {
		if command == "start" {
			a.notifyUnknownUser(message)
		}
		return
	}

	if seconds < 0 {
		seconds = int(defaultVPNDuration / time.Second)
	}
	duration := time.Duration(seconds) * time.Second

	switch command {
	case "start", "help":
		a.sendHelp(message.Chat.ID, duration)
	case "on":
		if !a.beginProvisioning(message.Chat.ID, duration) {
			a.sendText(message.Chat.ID, "A VPN operation is already running for this chat.")
		}
	case "off":
		if !a.requestDestroy(message.Chat.ID) {
			a.sendText(message.Chat.ID, "There is no running VPN for this chat.")
		}
	case "":
		// Ignore ordinary messages.
	default:
		log.Printf("unknown command from chat %d: %q", message.Chat.ID, command)
	}
}

func messageCommand(text string) string {
	fields := strings.Fields(text)
	if len(fields) == 0 || !strings.HasPrefix(fields[0], "/") {
		return ""
	}
	command := strings.TrimPrefix(fields[0], "/")
	if at := strings.IndexByte(command, '@'); at >= 0 {
		command = command[:at]
	}
	return strings.ToLower(command)
}

func (a *application) notifyUnknownUser(message *tgbotapi.Message) {
	firstName := message.Chat.FirstName
	username := message.Chat.UserName
	request := fmt.Sprintf("%s (@%s) %d requested access", firstName, username, message.Chat.ID)
	if _, err := a.bot.Send(tgbotapi.NewMessage(a.ownerID, request)); err != nil {
		log.Printf("notify owner: %v", err)
	}
	a.sendText(message.Chat.ID, "Hi stranger. This is a private bot.\nThe owner will allow your access if necessary.")
}

func (a *application) sendHelp(chatID int64, duration time.Duration) {
	text := fmt.Sprintf(`This bot creates a temporary standalone VPN server for %s and sends an .ovpn file for OpenVPN-compatible clients.

Commands:

/start /help — show this message
/on — create a VPN server
/off — destroy your VPN server

The server is destroyed automatically when its time expires.`, formatDuration(duration))
	a.sendText(chatID, text)
}

func (a *application) sendText(chatID int64, text string) {
	if _, err := a.bot.Send(tgbotapi.NewMessage(chatID, text)); err != nil {
		log.Printf("send message to chat %d: %v", chatID, err)
	}
}

func (a *application) beginProvisioning(chatID int64, duration time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), provisionTimeout)
	done := make(chan struct{})

	a.mu.Lock()
	if _, exists := a.sessions[chatID]; exists {
		a.mu.Unlock()
		cancel()
		return false
	}
	if _, err := os.Stat(a.statePath(chatID)); err == nil || !errors.Is(err, os.ErrNotExist) {
		a.mu.Unlock()
		cancel()
		return false
	}
	a.sessions[chatID] = &vpnSession{
		phase:           phaseProvisioning,
		duration:        duration,
		provisionCancel: cancel,
		provisionDone:   done,
	}
	a.mu.Unlock()

	go func() {
		defer cancel()
		a.provision(ctx, done, chatID, duration)
	}()
	return true
}

func (a *application) provision(ctx context.Context, done chan struct{}, chatID int64, duration time.Duration) {
	defer close(done)

	progress, err := a.bot.Send(tgbotapi.NewMessage(chatID, "Please wait while kitty is rolling. 🕛"))
	if err != nil {
		log.Printf("send provisioning message to chat %d: %v", chatID, err)
		a.resetProvisioning(chatID)
		return
	}
	cat, err := a.bot.Send(tgbotapi.NewDocument(chatID, tgbotapi.FilePath("kitty-roll.mp4")))
	if err != nil {
		log.Printf("send provisioning animation to chat %d: %v", chatID, err)
		a.deleteMessage(chatID, progress.MessageID)
		a.resetProvisioning(chatID)
		return
	}
	if !a.setProvisionMessages(chatID, progress.MessageID, cat.MessageID) {
		a.deleteMessage(chatID, progress.MessageID)
		a.deleteMessage(chatID, cat.MessageID)
		return
	}

	job, token, err := a.uploads.create(chatID, cat.MessageID, uploadJobTTL)
	if err != nil {
		log.Printf("create upload job for chat %d: %v", chatID, err)
		a.failProvisioning(chatID, "Could not create a secure upload token.")
		return
	}
	relayURL := a.relayBaseURL + uploadPathPrefix + job.ID
	if !a.setProvisionJob(chatID, job.ID) {
		a.uploads.delete(job.ID)
		return
	}

	args := []string{
		"apply",
		"-var=telegram-chat=" + strconv.FormatInt(chatID, 10),
		"-input=false",
		"-auto-approve",
		"-state=" + strconv.FormatInt(chatID, 10) + ".tfstate",
	}
	env := []string{
		"TF_VAR_relay_upload_url=" + relayURL,
		"TF_VAR_relay_token=" + token,
	}
	_, err = a.terraform(ctx, chatID, progress.MessageID, args, env)
	if err != nil {
		if errors.Is(err, context.Canceled) && a.isDestroying(chatID) {
			return
		}
		log.Printf("terraform apply for chat %d: %v", chatID, err)
		a.failProvisioning(chatID, "VPN creation failed; cleaning up partial resources.")
		return
	}

	if a.markApplyDone(chatID, job.ID) {
		a.activate(chatID, job.ID)
	}
}

func (a *application) setProvisionMessages(chatID int64, progressID, fileID int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	session, ok := a.sessions[chatID]
	if !ok || session.phase != phaseProvisioning {
		return false
	}
	session.progressMessageID = progressID
	session.fileMessageID = fileID
	return true
}

func (a *application) setProvisionJob(chatID int64, jobID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	session, ok := a.sessions[chatID]
	if !ok || session.phase != phaseProvisioning {
		return false
	}
	session.jobID = jobID
	session.readyTimer = time.AfterFunc(uploadJobTTL+uploadGracePeriod, func() {
		a.uploadTimedOut(chatID, jobID)
	})
	return true
}

func (a *application) resetProvisioning(chatID int64) {
	a.mu.Lock()
	session, ok := a.sessions[chatID]
	if ok && session.phase == phaseProvisioning {
		if session.provisionCancel != nil {
			session.provisionCancel()
		}
		if session.readyTimer != nil {
			session.readyTimer.Stop()
		}
		delete(a.sessions, chatID)
	}
	a.mu.Unlock()
}

func (a *application) failProvisioning(chatID int64, userMessage string) {
	a.sendText(chatID, userMessage)
	a.requestDestroy(chatID)
}

func (a *application) uploadTimedOut(chatID int64, jobID string) {
	a.mu.Lock()
	session, ok := a.sessions[chatID]
	timedOut := ok && session.phase == phaseProvisioning && session.jobID == jobID && !session.uploadDone
	a.mu.Unlock()
	if !timedOut {
		return
	}
	a.sendText(chatID, "The VPN server did not upload its configuration in time; cleaning it up.")
	a.requestDestroy(chatID)
}

func (a *application) markUploadDone(job uploadJob) {
	a.mu.Lock()
	session, ok := a.sessions[job.ChatID]
	if !ok || session.phase != phaseProvisioning || session.jobID != job.ID {
		a.mu.Unlock()
		return
	}
	session.uploadDone = true
	activate := session.applyDone
	a.mu.Unlock()
	if activate {
		a.activate(job.ChatID, job.ID)
	}
}

func (a *application) markApplyDone(chatID int64, jobID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	session, ok := a.sessions[chatID]
	if !ok || session.phase != phaseProvisioning || session.jobID != jobID {
		return false
	}
	session.applyDone = true
	session.provisionCancel = nil
	return session.uploadDone
}

func (a *application) activate(chatID int64, jobID string) {
	ctx, cancel := context.WithCancel(context.Background())

	a.mu.Lock()
	session, ok := a.sessions[chatID]
	if !ok || session.phase != phaseProvisioning || session.jobID != jobID ||
		!session.applyDone || !session.uploadDone {
		a.mu.Unlock()
		cancel()
		return
	}
	session.phase = phaseActive
	session.provisionCancel = nil
	session.countdownCancel = cancel
	if session.readyTimer != nil {
		session.readyTimer.Stop()
		session.readyTimer = nil
	}
	progressID := session.progressMessageID
	session.progressMessageID = 0
	duration := session.duration
	a.mu.Unlock()

	a.deleteMessage(chatID, progressID)
	countdown, err := a.bot.Send(tgbotapi.NewMessage(
		chatID,
		fmt.Sprintf("VPN will be available for %s", formatDuration(duration)),
	))
	if err != nil {
		log.Printf("send countdown to chat %d: %v", chatID, err)
	} else if !a.setCountdownMessage(chatID, countdown.MessageID) {
		a.deleteMessage(chatID, countdown.MessageID)
	}

	go a.countdown(ctx, chatID, duration)
}

func (a *application) setCountdownMessage(chatID int64, messageID int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	session, ok := a.sessions[chatID]
	if !ok || session.phase != phaseActive {
		return false
	}
	session.countdownMessageID = messageID
	return true
}

func (a *application) countdown(ctx context.Context, chatID int64, duration time.Duration) {
	deadline := time.Now().Add(duration)
	timer := time.NewTimer(duration)
	ticker := time.NewTicker(countdownInterval)
	defer timer.Stop()
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			a.requestDestroy(chatID)
			return
		case now := <-ticker.C:
			remaining := time.Until(deadline)
			if remaining < 0 {
				remaining = 0
			}
			messageID := a.countdownMessage(chatID)
			if messageID == 0 {
				continue
			}
			edit := tgbotapi.NewEditMessageText(
				chatID,
				messageID,
				fmt.Sprintf("VPN will be available for %s %s", clocks[int(now.Unix())%len(clocks)], formatDuration(remaining)),
			)
			if _, err := a.bot.Send(edit); err != nil {
				log.Printf("update countdown for chat %d: %v", chatID, err)
			}
		}
	}
}

func (a *application) countdownMessage(chatID int64) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	session, ok := a.sessions[chatID]
	if !ok || session.phase != phaseActive {
		return 0
	}
	return session.countdownMessageID
}

func (a *application) requestDestroy(chatID int64) bool {
	a.mu.Lock()
	session, ok := a.sessions[chatID]
	recovered := !ok
	if !ok {
		if _, err := os.Stat(a.statePath(chatID)); err != nil {
			a.mu.Unlock()
			return false
		}
		provisionDone := make(chan struct{})
		close(provisionDone)
		session = &vpnSession{
			phase:         phaseDestroying,
			provisionDone: provisionDone,
		}
		a.sessions[chatID] = session
	}
	if !recovered && session.phase == phaseDestroying {
		a.mu.Unlock()
		return true
	}
	session.phase = phaseDestroying
	if session.provisionCancel != nil {
		session.provisionCancel()
		session.provisionCancel = nil
	}
	if session.countdownCancel != nil {
		session.countdownCancel()
		session.countdownCancel = nil
	}
	if session.readyTimer != nil {
		session.readyTimer.Stop()
		session.readyTimer = nil
	}
	wait := session.provisionDone
	jobID := session.jobID
	a.mu.Unlock()

	if jobID != "" {
		a.uploads.delete(jobID)
	}
	go a.destroy(chatID, wait)
	return true
}

func (a *application) isDestroying(chatID int64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	session, ok := a.sessions[chatID]
	return ok && session.phase == phaseDestroying
}

func (a *application) destroy(chatID int64, provisionDone <-chan struct{}) {
	if provisionDone != nil {
		<-provisionDone
	}

	progressID, fileID, countdownID := a.sessionMessages(chatID)
	a.deleteMessage(chatID, progressID)
	a.deleteMessage(chatID, fileID)
	a.deleteMessage(chatID, countdownID)

	progress, progressErr := a.bot.Send(tgbotapi.NewMessage(chatID, "Please wait while kitty is unrolling. 🕛"))
	if progressErr != nil {
		log.Printf("send destroy message to chat %d: %v", chatID, progressErr)
	}
	cat, catErr := a.bot.Send(tgbotapi.NewDocument(chatID, tgbotapi.FilePath("kitty-unroll.mp4")))
	if catErr != nil {
		log.Printf("send destroy animation to chat %d: %v", chatID, catErr)
	}

	progressMessageID := progress.MessageID
	args := []string{
		"destroy",
		"-var=telegram-chat=" + strconv.FormatInt(chatID, 10),
		"-input=false",
		"-auto-approve",
		"-state=" + strconv.FormatInt(chatID, 10) + ".tfstate",
	}
	destroyContext, cancel := context.WithTimeout(context.Background(), destroyTimeout)
	defer cancel()
	_, err := a.terraform(destroyContext, chatID, progressMessageID, args, nil)

	a.deleteMessage(chatID, progress.MessageID)
	a.deleteMessage(chatID, cat.MessageID)
	if err != nil {
		log.Printf("terraform destroy for chat %d: %v", chatID, err)
		a.mu.Lock()
		if session, ok := a.sessions[chatID]; ok && session.phase == phaseDestroying {
			session.phase = phaseDestroyFailed
		}
		a.mu.Unlock()
		a.sendText(chatID, "VPN cleanup failed. Use /off to retry.")
		return
	}

	a.removeStateFiles(chatID)
	a.mu.Lock()
	delete(a.sessions, chatID)
	a.mu.Unlock()
}

func (a *application) statePath(chatID int64) string {
	return filepath.Join(a.terraformDir, strconv.FormatInt(chatID, 10)+".tfstate")
}

func (a *application) removeStateFiles(chatID int64) {
	for _, path := range []string{a.statePath(chatID), a.statePath(chatID) + ".backup"} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("remove Terraform state %s: %v", path, err)
		}
	}
}

func (a *application) sessionMessages(chatID int64) (progressID, fileID, countdownID int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	session, ok := a.sessions[chatID]
	if !ok {
		return 0, 0, 0
	}
	progressID = session.progressMessageID
	fileID = session.fileMessageID
	countdownID = session.countdownMessageID
	session.progressMessageID = 0
	session.fileMessageID = 0
	session.countdownMessageID = 0
	return progressID, fileID, countdownID
}

func (a *application) deleteMessage(chatID int64, messageID int) {
	if messageID == 0 {
		return
	}
	if _, err := a.bot.Send(tgbotapi.NewDeleteMessage(chatID, messageID)); err != nil {
		log.Printf("delete message %d in chat %d: %v", messageID, chatID, err)
	}
}

func (a *application) runTerraform(
	ctx context.Context,
	chatID int64,
	messageID int,
	args []string,
	extraEnv []string,
) (int, error) {
	command := exec.CommandContext(ctx, "terraform", args...)
	command.Dir = a.terraformDir
	command.Env = environmentWithOverrides(os.Environ(), extraEnv)
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	if err := command.Start(); err != nil {
		return 0, err
	}

	done := make(chan error, 1)
	go func() {
		done <- command.Wait()
	}()

	ticker := time.NewTicker(progressInterval)
	defer ticker.Stop()
	rolls := 1
	for {
		select {
		case err := <-done:
			return rolls, err
		case <-ticker.C:
			rolls++
			if messageID == 0 {
				continue
			}
			edit := tgbotapi.NewEditMessageText(
				chatID,
				messageID,
				fmt.Sprintf("Please wait while kitty is rolling. %s %d rolls", clocks[rolls%len(clocks)], rolls),
			)
			if _, err := a.bot.Send(edit); err != nil {
				log.Printf("update terraform progress for chat %d: %v", chatID, err)
			}
		}
	}
}

func environmentWithOverrides(environment, overrides []string) []string {
	if len(overrides) == 0 {
		return environment
	}
	overrideKeys := make(map[string]struct{}, len(overrides))
	for _, entry := range overrides {
		key, _, ok := strings.Cut(entry, "=")
		if ok {
			overrideKeys[key] = struct{}{}
		}
	}
	result := make([]string, 0, len(environment)+len(overrides))
	for _, entry := range environment {
		key, _, ok := strings.Cut(entry, "=")
		if _, overridden := overrideKeys[key]; ok && overridden {
			continue
		}
		result = append(result, entry)
	}
	return append(result, overrides...)
}

func formatDuration(duration time.Duration) string {
	if duration < 0 {
		duration = 0
	}
	totalSeconds := int64(duration.Round(time.Second) / time.Second)
	hours := totalSeconds / 3600
	minutes := (totalSeconds % 3600) / 60
	seconds := totalSeconds % 60
	if hours > 0 {
		return fmt.Sprintf("%02d:%02d:%02d", hours, minutes, seconds)
	}
	return fmt.Sprintf("%02d:%02d", minutes, seconds)
}

type runtimeConfig struct {
	token      string
	domain     string
	port       string
	cert       string
	key        string
	ownerID    int64
	publicURL  string
	listenAddr string
}

func loadRuntimeConfig() (runtimeConfig, error) {
	config := runtimeConfig{
		token:  os.Getenv("BOT_APITOKEN"),
		domain: os.Getenv("BOT_DOMAIN"),
		port:   os.Getenv("BOT_PORT"),
		cert:   os.Getenv("BOT_CERT"),
		key:    os.Getenv("BOT_KEY"),
	}
	owner := os.Getenv("BOT_OWNER")
	if config.token == "" || config.domain == "" || config.cert == "" || config.key == "" || owner == "" {
		return runtimeConfig{}, errors.New("BOT_APITOKEN, BOT_DOMAIN, BOT_CERT, BOT_KEY and BOT_OWNER are required")
	}
	if config.port == "" {
		config.port = "8443"
	}
	portNumber, err := strconv.Atoi(config.port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return runtimeConfig{}, fmt.Errorf("invalid BOT_PORT %q", config.port)
	}
	config.ownerID, err = strconv.ParseInt(owner, 10, 64)
	if err != nil {
		return runtimeConfig{}, fmt.Errorf("invalid BOT_OWNER: %w", err)
	}
	for name, path := range map[string]string{"BOT_CERT": config.cert, "BOT_KEY": config.key} {
		if _, err := os.Stat(path); err != nil {
			return runtimeConfig{}, fmt.Errorf("%s: %w", name, err)
		}
	}
	if _, err := os.Stat("config.json"); err != nil {
		return runtimeConfig{}, fmt.Errorf("config.json: %w", err)
	}

	host := net.JoinHostPort(config.domain, config.port)
	config.publicURL = (&url.URL{Scheme: "https", Host: host}).String()
	config.listenAddr = ":" + config.port
	return config, nil
}

func run() error {
	config, err := loadRuntimeConfig()
	if err != nil {
		return err
	}

	telegramHTTPClient := &http.Client{Timeout: 30 * time.Second}
	bot, err := tgbotapi.NewBotAPIWithClient(config.token, tgbotapi.APIEndpoint, telegramHTTPClient)
	if err != nil {
		return fmt.Errorf("connect to Telegram: %w", err)
	}
	log.Printf("Authorized on account %s", bot.Self.UserName)

	webhookPath := "/" + config.token
	webhook, err := tgbotapi.NewWebhook(config.publicURL + webhookPath)
	if err != nil {
		return fmt.Errorf("create webhook: %w", err)
	}
	if _, err := bot.Request(webhook); err != nil {
		return fmt.Errorf("set webhook: %w", err)
	}
	if info, err := bot.GetWebhookInfo(); err != nil {
		return fmt.Errorf("get webhook info: %w", err)
	} else if info.LastErrorDate != 0 {
		log.Printf("Telegram callback failed: %s", info.LastErrorMessage)
	}

	terraformDir, err := filepath.Abs("..")
	if err != nil {
		return fmt.Errorf("resolve Terraform directory: %w", err)
	}
	app := newApplication(bot, config.ownerID, config.publicURL, terraformDir)
	updates := bot.ListenForWebhook(webhookPath)
	http.Handle(uploadPathPrefix, app.uploadHandler())

	server := &http.Server{
		Addr:              config.listenAddr,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	serverErrors := make(chan error, 1)
	go func() {
		serverErrors <- server.ListenAndServeTLS(config.cert, config.key)
	}()

	for {
		select {
		case err := <-serverErrors:
			return fmt.Errorf("HTTPS server: %w", err)
		case update, ok := <-updates:
			if !ok {
				return errors.New("Telegram update channel closed")
			}
			if update.Message == nil {
				continue
			}
			app.handleMessage(update.Message)
		}
	}
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
