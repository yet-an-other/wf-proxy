package events

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const (
	DefaultChannelCap    = 1000
	DefaultBatchSize     = 1000
	DefaultFlushInterval = 15 * time.Minute
	DefaultRetryQueueCap = 10000
	DefaultBaseBackoff   = 5 * time.Second
	DefaultMaxBackoff    = 5 * time.Minute

	DropChannelFull    = "channel_full"
	DropRetryQueueFull = "retry_queue_full"
	DropShutdown       = "shutdown_timeout"
)

// Metrics records S3 sink flush and drop counters.
type Metrics interface {
	RecordS3Flush(ctx context.Context, status string)
	RecordS3EventsDropped(ctx context.Context, reason string, count int64)
}

// SinkConfig configures a Sink. Zero values pick production defaults from ADR 0004.
type SinkConfig struct {
	Putter        ObjectPutter
	ProcessID     string
	Logger        *slog.Logger
	Metrics       Metrics
	Now           func() time.Time
	Jitter        func(time.Duration) time.Duration
	ChannelCap    int
	BatchSize     int
	FlushInterval time.Duration
	RetryQueueCap int
	BaseBackoff   time.Duration
	MaxBackoff    time.Duration
}

type pendingBatch struct {
	key       string
	body      []byte
	count     int
	attempts  int
	nextRetry time.Time
}

// Sink batches Watch Usage Events into UTC-partitioned gzipped NDJSON uploads with bounded retry.
type Sink struct {
	putter        ObjectPutter
	processID     string
	logger        *slog.Logger
	metrics       Metrics
	now           func() time.Time
	jitter        func(time.Duration) time.Duration
	batchSize     int
	flushInterval time.Duration
	retryQueueCap int
	baseBackoff   time.Duration
	maxBackoff    time.Duration

	ch       chan WatchUsageEvent
	done     chan struct{}
	seq      atomic.Uint64
	buffered atomic.Int64

	workCtx   context.Context
	cancel    context.CancelFunc
	startOnce sync.Once
	stopOnce  sync.Once
}

// NewSink creates a Sink. Call Start to run its background flush loop.
func NewSink(cfg SinkConfig) *Sink {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	jitterFn := cfg.Jitter
	if jitterFn == nil {
		jitterFn = defaultJitter
	}
	chCap := cfg.ChannelCap
	if chCap <= 0 {
		chCap = DefaultChannelCap
	}
	batchSize := cfg.BatchSize
	if batchSize <= 0 {
		batchSize = DefaultBatchSize
	}
	flushInterval := cfg.FlushInterval
	if flushInterval <= 0 {
		flushInterval = DefaultFlushInterval
	}
	retryCap := cfg.RetryQueueCap
	if retryCap <= 0 {
		retryCap = DefaultRetryQueueCap
	}
	baseBackoff := cfg.BaseBackoff
	if baseBackoff <= 0 {
		baseBackoff = DefaultBaseBackoff
	}
	maxBackoff := cfg.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = DefaultMaxBackoff
	}

	workCtx, cancel := context.WithCancel(context.Background())
	return &Sink{
		putter:        cfg.Putter,
		processID:     cfg.ProcessID,
		logger:        logger,
		metrics:       cfg.Metrics,
		now:           nowFn,
		jitter:        jitterFn,
		batchSize:     batchSize,
		flushInterval: flushInterval,
		retryQueueCap: retryCap,
		baseBackoff:   baseBackoff,
		maxBackoff:    maxBackoff,
		ch:            make(chan WatchUsageEvent, chCap),
		done:          make(chan struct{}),
		workCtx:       workCtx,
		cancel:        cancel,
	}
}

// Start launches the background batching and upload goroutine.
func (s *Sink) Start() {
	if s == nil {
		return
	}
	s.startOnce.Do(func() {
		go s.run()
	})
}

// Enqueue performs a non-blocking send to the event channel. Drops immediately when full.
func (s *Sink) Enqueue(ev WatchUsageEvent) {
	if s == nil {
		return
	}
	select {
	case s.ch <- ev:
	default:
		s.logger.Error("s3 event channel full, dropping event", "request_id", ev.RequestID)
		if s.metrics != nil {
			s.metrics.RecordS3EventsDropped(context.Background(), DropChannelFull, 1)
		}
	}
}

// PendingEvents returns the approximate count of events in the channel, current batch, and retry queue.
func (s *Sink) PendingEvents() int64 {
	if s == nil {
		return 0
	}
	return int64(len(s.ch)) + s.buffered.Load()
}

// Shutdown closes the event channel and flushes remaining batches until ctx expires.
func (s *Sink) Shutdown(ctx context.Context) {
	if s == nil {
		return
	}
	if ctx.Err() != nil {
		s.cancel()
	}
	s.Start()
	s.stopOnce.Do(func() { close(s.ch) })
	select {
	case <-s.done:
	case <-ctx.Done():
		s.cancel()
		<-s.done
	}
}

func (s *Sink) run() {
	defer close(s.done)
	defer s.cancel()
	ctx := s.workCtx

	var (
		batch         []WatchUsageEvent
		retryQueue    []pendingBatch
		retryEvents   int
		shutdownDrops int
	)

	updateBuffered := func() {
		s.buffered.Store(int64(len(batch) + retryEvents))
	}

	enqueueRetry := func(pb pendingBatch) {
		if pb.count > s.retryQueueCap {
			s.logger.Error("s3 batch exceeds retry queue cap, dropping batch",
				"key", pb.key, "events", pb.count, "cap", s.retryQueueCap)
			if s.metrics != nil {
				s.metrics.RecordS3EventsDropped(context.Background(), DropRetryQueueFull, int64(pb.count))
			}
			return
		}
		for len(retryQueue) > 0 && retryEvents+pb.count > s.retryQueueCap {
			dropped := retryQueue[0]
			retryQueue = retryQueue[1:]
			retryEvents -= dropped.count
			s.logger.Error("s3 retry queue full, dropping oldest batch",
				"key", dropped.key, "events", dropped.count)
			if s.metrics != nil {
				s.metrics.RecordS3EventsDropped(context.Background(), DropRetryQueueFull, int64(dropped.count))
			}
		}
		pb.attempts++
		pb.nextRetry = s.now().Add(s.backoff(pb.attempts))
		retryQueue = append(retryQueue, pb)
		retryEvents += pb.count
	}

	flushBatch := func(events []WatchUsageEvent) {
		if len(events) == 0 {
			return
		}
		if ctx.Err() != nil {
			shutdownDrops += len(events)
			return
		}
		batches, err := s.buildBatches(events)
		if err != nil {
			s.logger.Error("failed to encode s3 event batch", "error", err, "events", len(events))
			if s.metrics != nil {
				s.metrics.RecordS3Flush(ctx, "error")
			}
			return
		}
		for _, pb := range batches {
			if ctx.Err() != nil {
				shutdownDrops += pb.count
				continue
			}
			if err := s.putter.PutObject(ctx, pb.key, pb.body); err != nil {
				if s.metrics != nil {
					s.metrics.RecordS3Flush(ctx, "error")
				}
				if ctx.Err() != nil {
					shutdownDrops += pb.count
					continue
				}
				s.logger.Error("s3 put failed, queueing retry", "key", pb.key, "events", pb.count, "error", err)
				enqueueRetry(pb)
				continue
			}
			if s.metrics != nil {
				s.metrics.RecordS3Flush(ctx, "ok")
			}
		}
	}

	drainRetries := func(force bool) {
		if len(retryQueue) == 0 {
			return
		}
		now := s.now()
		kept := retryQueue[:0]
		for i, pb := range retryQueue {
			if !force && pb.nextRetry.After(now) {
				kept = append(kept, pb)
				continue
			}
			if ctx.Err() != nil {
				kept = append(kept, retryQueue[i:]...)
				break
			}
			if err := s.putter.PutObject(ctx, pb.key, pb.body); err != nil {
				s.logger.Error("s3 retry put failed",
					"key", pb.key, "events", pb.count, "attempt", pb.attempts+1, "error", err)
				if s.metrics != nil {
					s.metrics.RecordS3Flush(ctx, "error")
				}
				if ctx.Err() == nil {
					pb.attempts++
					pb.nextRetry = now.Add(s.backoff(pb.attempts))
				}
				kept = append(kept, pb)
				continue
			}
			retryEvents -= pb.count
			if s.metrics != nil {
				s.metrics.RecordS3Flush(ctx, "ok")
			}
		}
		retryQueue = kept
	}

	flushTimer := time.NewTimer(s.flushInterval)
	defer flushTimer.Stop()

	retryTimer := time.NewTimer(0)
	if !retryTimer.Stop() {
		select {
		case <-retryTimer.C:
		default:
		}
	}
	defer retryTimer.Stop()

	resetRetryTimer := func() {
		if !retryTimer.Stop() {
			select {
			case <-retryTimer.C:
			default:
			}
		}
		if len(retryQueue) == 0 || ctx.Err() != nil {
			return
		}
		earliest := retryQueue[0].nextRetry
		for _, pb := range retryQueue[1:] {
			if pb.nextRetry.Before(earliest) {
				earliest = pb.nextRetry
			}
		}
		wait := earliest.Sub(s.now())
		if wait < 0 {
			wait = 0
		}
		retryTimer.Reset(wait)
	}

	resetFlushTimer := func() {
		if !flushTimer.Stop() {
			select {
			case <-flushTimer.C:
			default:
			}
		}
		flushTimer.Reset(s.flushInterval)
	}

	for {
		select {
		case ev, ok := <-s.ch:
			if !ok {
				flushBatch(batch)
				drainRetries(true)
				shutdownDrops += retryEvents
				if shutdownDrops > 0 {
					s.logger.Error("s3 shutdown timed out, dropping pending events", "events", shutdownDrops)
					if s.metrics != nil {
						s.metrics.RecordS3EventsDropped(context.Background(), DropShutdown, int64(shutdownDrops))
					}
				}
				s.buffered.Store(0)
				return
			}
			if ctx.Err() != nil {
				shutdownDrops++
				continue
			}
			batch = append(batch, ev)
			if len(batch) >= s.batchSize {
				flushBatch(batch)
				batch = nil
				resetFlushTimer()
				resetRetryTimer()
			}
			updateBuffered()

		case <-flushTimer.C:
			if len(batch) > 0 {
				flushBatch(batch)
				batch = nil
				resetRetryTimer()
			}
			resetFlushTimer()
			updateBuffered()

		case <-retryTimer.C:
			drainRetries(false)
			resetRetryTimer()
			updateBuffered()
		}
	}
}

func (s *Sink) buildBatches(events []WatchUsageEvent) ([]pendingBatch, error) {
	now := s.now().UTC()
	grouped := make(map[string][]WatchUsageEvent)
	for _, ev := range events {
		dt := ev.partitionDate(now)
		grouped[dt] = append(grouped[dt], ev)
	}
	dates := make([]string, 0, len(grouped))
	for dt := range grouped {
		dates = append(dates, dt)
	}
	slices.Sort(dates)

	unixMS := now.UnixMilli()
	out := make([]pendingBatch, 0, len(dates))
	for _, dt := range dates {
		evs := grouped[dt]
		body, err := encodeNDJSONGzip(evs)
		if err != nil {
			return nil, err
		}
		key := fmt.Sprintf("raw/dt=%s/%d-%s-%d.ndjson.gz", dt, unixMS, s.processID, s.seq.Add(1))
		out = append(out, pendingBatch{
			key:   key,
			body:  body,
			count: len(evs),
		})
	}
	return out, nil
}

func encodeNDJSONGzip(events []WatchUsageEvent) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	for _, ev := range events {
		line, err := json.Marshal(ev)
		if err != nil {
			_ = gz.Close()
			return nil, err
		}
		if _, err := gz.Write(line); err != nil {
			_ = gz.Close()
			return nil, err
		}
		if _, err := gz.Write([]byte{'\n'}); err != nil {
			_ = gz.Close()
			return nil, err
		}
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (s *Sink) backoff(attempts int) time.Duration {
	delay := s.baseBackoff
	for i := 1; i < attempts && delay < s.maxBackoff; i++ {
		if delay > s.maxBackoff/2 {
			delay = s.maxBackoff
			break
		}
		delay *= 2
	}
	if delay > s.maxBackoff {
		delay = s.maxBackoff
	}
	return s.jitter(delay)
}

func defaultJitter(d time.Duration) time.Duration {
	half := d / 2
	if half <= 0 {
		return d
	}
	return half + time.Duration(rand.Int64N(int64(half)+1))
}
