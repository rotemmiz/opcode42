package tui

import "time"

const (
	reconnectBase = time.Second
	reconnectMax  = 30 * time.Second
)

func reconnectDelay(attempt int) time.Duration {
	const maxShift = 5 // reconnectBase<<5 = 32s already exceeds reconnectMax (30s)
	if attempt > maxShift {
		attempt = maxShift
	}
	delay := reconnectBase << attempt
	if delay > reconnectMax {
		delay = reconnectMax
	}
	return delay
}
