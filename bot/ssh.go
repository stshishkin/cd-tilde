package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	maxConfigBytes  = 256 << 10
	sshPollInterval = 5 * time.Second
	sshUser         = "vpn-export"
	remoteConfig    = "/home/vpn-export/client.ovpn"
)

func (a *application) pullVPNConfig(ctx context.Context, chatID int64) ([]byte, error) {
	host, err := a.terraformIP(ctx, chatID)
	if err != nil {
		return nil, err
	}

	timer := time.NewTimer(0)
	defer timer.Stop()
	var lastErr error
	for {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf(
				"wait for %s on %s (last SSH error: %v): %w",
				remoteConfig,
				host,
				lastErr,
				ctx.Err(),
			)
		case <-timer.C:
			config, err := a.readVPNConfig(ctx, chatID, host)
			if err == nil {
				return config, nil
			}
			lastErr = err
			timer.Reset(sshPollInterval)
		}
	}
}

func (a *application) terraformIP(ctx context.Context, chatID int64) (string, error) {
	stateName := strconv.FormatInt(chatID, 10) + ".tfstate"
	command := exec.CommandContext(
		ctx,
		"terraform",
		"output",
		"-raw",
		"-state="+stateName,
		"ip",
	)
	command.Dir = a.terraformDir
	output, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("read Terraform IP output: %w", err)
	}
	host := strings.TrimSpace(string(output))
	ip := net.ParseIP(host)
	if ip == nil || ip.To4() == nil {
		return "", fmt.Errorf("Terraform returned invalid IPv4 address %q", host)
	}
	return ip.String(), nil
}

func (a *application) readVPNConfig(ctx context.Context, chatID int64, host string) ([]byte, error) {
	stdout := newLimitedBuffer(maxConfigBytes)
	stderr := newLimitedBuffer(16 << 10)
	command := exec.CommandContext(
		ctx,
		"ssh",
		"-T",
		"-i", a.sshPrivateKey,
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=10",
		"-o", "ConnectionAttempts=1",
		"-o", "IdentitiesOnly=yes",
		"-o", "LogLevel=ERROR",
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "UserKnownHostsFile="+a.knownHostsPath(chatID),
		sshUser+"@"+host,
		"cat -- "+remoteConfig,
	)
	command.Stdout = stdout
	command.Stderr = stderr
	if err := command.Run(); err != nil {
		if detail := strings.TrimSpace(string(stderr.Bytes())); detail != "" {
			return nil, fmt.Errorf("SSH read failed: %w: %s", err, detail)
		}
		return nil, fmt.Errorf("SSH read failed: %w", err)
	}
	if stdout.Overflowed() {
		return nil, fmt.Errorf("VPN configuration exceeds %d bytes", maxConfigBytes)
	}
	if len(stdout.Bytes()) == 0 {
		return nil, errors.New("VPN configuration is empty")
	}
	return append([]byte(nil), stdout.Bytes()...), nil
}

func (a *application) knownHostsPath(chatID int64) string {
	return filepath.Join(
		a.terraformDir,
		"."+strconv.FormatInt(chatID, 10)+".known_hosts",
	)
}

type limitedBuffer struct {
	data     []byte
	limit    int
	overflow bool
}

func newLimitedBuffer(limit int) *limitedBuffer {
	capacity := limit
	if capacity > 4<<10 {
		capacity = 4 << 10
	}
	if capacity < 0 {
		capacity = 0
	}
	return &limitedBuffer{
		data:  make([]byte, 0, capacity),
		limit: limit,
	}
}

func (b *limitedBuffer) Write(contents []byte) (int, error) {
	originalLength := len(contents)
	remaining := b.limit - len(b.data)
	if remaining < len(contents) {
		b.overflow = true
		if remaining <= 0 {
			contents = nil
		} else {
			contents = contents[:remaining]
		}
	}
	b.data = append(b.data, contents...)
	return originalLength, nil
}

func (b *limitedBuffer) Bytes() []byte {
	return b.data
}

func (b *limitedBuffer) Overflowed() bool {
	return b.overflow
}
