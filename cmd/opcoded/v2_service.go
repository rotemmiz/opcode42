package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/rotemmiz/opcode42/internal/serverv2"
)

// This file is read by the released OpenCode clients to adopt a managed service.
type serviceRegistration struct {
	ID       string `json:"id"`
	Version  string `json:"version"`
	URL      string `json:"url"`
	PID      int    `json:"pid"`
	Password string `json:"password"`
}

func registerManagedService(ctx context.Context, stop context.CancelFunc, address, password string) (func(), error) {
	state := os.Getenv("XDG_STATE_HOME")
	if state == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		state = filepath.Join(home, ".local", "state")
	}
	directory := filepath.Join(state, "opencode")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(directory, "service.json")
	record := serviceRegistration{ID: rand.Text(), Version: serverv2.ManagedServiceVersion, URL: "http://" + address,
		PID: os.Getpid(), Password: password}
	temp, err := os.CreateTemp(directory, ".service-*.tmp")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(temp.Name()) }()
	writeErr := json.NewEncoder(temp).Encode(record)
	closeErr := temp.Close()
	if writeErr != nil {
		return nil, writeErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if err := os.Rename(temp.Name(), path); err != nil {
		return nil, fmt.Errorf("register managed V2 service: %w", err)
	}
	owns := func() bool {
		data, err := os.ReadFile(path)
		var current serviceRegistration
		return err == nil && json.Unmarshal(data, &current) == nil && current == record
	}
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !owns() {
					stop()
					return
				}
			}
		}
	}()
	return func() {
		if owns() {
			_ = os.Remove(path)
		}
	}, nil
}
