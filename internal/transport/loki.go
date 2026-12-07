package transport

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/edaniel30/loki-logger-go/internal/client"
	"github.com/edaniel30/loki-logger-go/types"
)

// LokiTransport sends log entries to a Grafana Loki server.
// It batches entries for efficiency and flushes periodically.
type LokiTransport struct {
	client        *client.Client
	buffer        []*types.Entry
	batchSize     int
	flushInterval time.Duration
	timeout       time.Duration
	onFlushError  func(error)
	mu            sync.Mutex
	stopCh        chan struct{}
	doneCh        chan struct{} // signals when background flusher is done
}

// LokiTransportConfig configures a LokiTransport instance.
type LokiTransportConfig struct {
	// LokiURL is the base URL of the Loki server
	LokiURL string

	// LokiUsername is the username for basic auth (optional)
	LokiUsername string

	// LokiPassword is the password for basic auth (optional)
	LokiPassword string

	// BatchSize is the number of entries to batch before sending
	BatchSize int

	// FlushInterval is how often to flush regardless of batch size
	FlushInterval time.Duration

	// MaxRetries is the number of retry attempts for failed requests
	MaxRetries int

	// Timeout is the timeout for all operations (HTTP requests, flush, shutdown)
	Timeout time.Duration

	// OnFlushError is an optional callback invoked when a flush fails,
	// including both background periodic flushes and synchronous flushes
	// triggered by Write. If nil, flush errors are silently discarded.
	// The callback may be invoked concurrently and must be non-blocking.
	OnFlushError func(error)

	// Custom headers for the underlying connection to the Loki server
	Headers map[string]string
}

// NewLokiTransport creates a new Loki transport with the given configuration.
func NewLokiTransport(config *LokiTransportConfig) *LokiTransport {
	lt := &LokiTransport{
		client:        client.NewClient(config.LokiURL, config.LokiUsername, config.LokiPassword, config.Timeout, config.MaxRetries, config.Headers),
		buffer:        make([]*types.Entry, 0, config.BatchSize),
		batchSize:     config.BatchSize,
		flushInterval: config.FlushInterval,
		timeout:       config.Timeout,
		onFlushError:  config.OnFlushError,
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
	}

	// Start background flusher
	go lt.backgroundFlusher()

	return lt
}

func (lt *LokiTransport) Name() string {
	return "loki"
}

// Write adds entries to the buffer and flushes if batch size is reached.
func (lt *LokiTransport) Write(ctx context.Context, entries ...*types.Entry) error {
	lt.mu.Lock()
	lt.buffer = append(lt.buffer, entries...)
	shouldFlush := len(lt.buffer) >= lt.batchSize
	lt.mu.Unlock()

	if shouldFlush {
		return lt.Flush(ctx)
	}

	return nil
}

// Flush sends all buffered entries to Loki immediately.
func (lt *LokiTransport) Flush(ctx context.Context) error {
	lt.mu.Lock()
	if len(lt.buffer) == 0 {
		lt.mu.Unlock()
		return nil
	}

	// Take ownership of current buffer and allocate new one
	// This avoids race conditions by not reusing the underlying array
	toSend := lt.buffer
	lt.buffer = make([]*types.Entry, 0, lt.batchSize)
	lt.mu.Unlock()

	// Send to Loki - no conversion needed, both use types.Entry
	if err := lt.client.Push(ctx, toSend); err != nil {
		err = fmt.Errorf("failed to push to Loki: %w", err)
		if lt.onFlushError != nil {
			lt.onFlushError(err)
		}
		return err
	}

	return nil
}

// Close stops the background flusher and flushes remaining entries.
// It waits up to the configured Timeout for graceful shutdown.
func (lt *LokiTransport) Close() error {
	// Signal shutdown
	close(lt.stopCh)

	// Wait for background flusher to finish with timeout
	shutdownTimer := time.NewTimer(lt.timeout)
	defer shutdownTimer.Stop()

	select {
	case <-lt.doneCh:
		// Clean shutdown completed
		return nil
	case <-shutdownTimer.C:
		// Timeout waiting for shutdown
		return fmt.Errorf("timeout waiting for background flusher to shutdown after %v", lt.timeout)
	}
}

// backgroundFlusher periodically flushes buffered entries.
func (lt *LokiTransport) backgroundFlusher() {
	defer close(lt.doneCh) // Signal completion when done

	ticker := time.NewTicker(lt.flushInterval)
	defer ticker.Stop()

	// Helper to flush with timeout
	doFlush := func() {
		ctx, cancel := context.WithTimeout(context.Background(), lt.timeout)
		defer cancel()
		_ = lt.Flush(ctx) //nolint:errcheck // errors reported via onFlushError callback inside Flush
	}

	for {
		select {
		case <-ticker.C:
			doFlush()

		case <-lt.stopCh:
			// Perform final flush before exiting
			doFlush()
			return
		}
	}
}
