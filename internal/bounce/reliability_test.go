package bounce_test

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/knadh/listmonk/internal/bounce"
	"github.com/knadh/listmonk/models"
)

func uid75631DiscardLogger() *log.Logger {
	return log.New(io.Discard, "", 0)
}

type uid75631SharedStore struct {
	mu     sync.Mutex
	events map[string]models.Bounce
	counts map[string]int
	status map[string]string
	writes atomic.Int64
	delay  time.Duration
}

func newUID75631SharedStore(delay time.Duration) *uid75631SharedStore {
	return &uid75631SharedStore{
		events: map[string]models.Bounce{},
		counts: map[string]int{},
		status: map[string]string{},
		delay:  delay,
	}
}

func (s *uid75631SharedStore) record(b models.Bounce) error {
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	s.writes.Add(1)

	s.mu.Lock()
	defer s.mu.Unlock()

	key := b.EventIdentityKey()
	if _, exists := s.events[key]; exists {
		return nil
	}
	s.events[key] = b

	subject := b.SubscriberUUID
	if subject == "" {
		subject = strings.ToLower(b.Email)
	}
	s.counts[subject]++
	if s.counts[subject] >= 2 {
		s.status[subject] = "blocklisted"
	}
	return nil
}

func (s *uid75631SharedStore) snapshot() (int, int, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	subject := "same@example.com"
	return len(s.events), s.counts[subject], s.status[subject]
}

func TestUID75631ManagerRetriesTransientStorageFailure(t *testing.T) {
	var attempts atomic.Int32
	var saved atomic.Int32

	m, err := bounce.New(bounce.Opt{
		WorkerCount:          1,
		QueueSize:            16,
		RetryInitialInterval: time.Millisecond,
		RetryMaxInterval:     2 * time.Millisecond,
		RecordBounceCB: func(b models.Bounce) error {
			if attempts.Add(1) < 3 {
				return errors.New("storage temporarily unavailable")
			}
			saved.Add(1)
			return nil
		},
	}, nil, uid75631DiscardLogger())
	if err != nil {
		t.Fatal(err)
	}
	go m.Run()

	b := models.Bounce{
		Email:     "retry@example.com",
		Type:      models.BounceTypeHard,
		Source:    "test",
		CreatedAt: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC),
		Meta:      []byte(`{"diagnostic":"temporary storage recovery"}`),
	}
	if err := m.Record(b); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		m.WaitIdle()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("retry did not complete within 2s; attempts=%d saved=%d", attempts.Load(), saved.Load())
	}

	if attempts.Load() < 3 || saved.Load() != 1 {
		t.Fatalf("attempts=%d saved=%d; want at least three attempts and one saved", attempts.Load(), saved.Load())
	}
}

func TestUID75631TwoInstancesSharedStoreThresholdAndDuplicates(t *testing.T) {
	store := newUID75631SharedStore(0)
	newManager := func() *bounce.Manager {
		m, err := bounce.New(bounce.Opt{
			WorkerCount:          4,
			QueueSize:            32,
			RetryInitialInterval: time.Millisecond,
			RecordBounceCB:       store.record,
		}, nil, uid75631DiscardLogger())
		if err != nil {
			t.Fatal(err)
		}
		go m.Run()
		return m
	}

	m1 := newManager()
	m2 := newManager()

	baseTime := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	event1 := models.Bounce{
		Email:          "same@example.com",
		Type:           models.BounceTypeHard,
		Source:         "receiver-a",
		ReportID:       "report-one",
		ReportIdentity: "shared-mailbox",
		CreatedAt:      baseTime,
		Meta:           []byte(`{"diagnostic":"550 5.1.1 first report"}`),
	}
	event2 := models.Bounce{
		Email:          "same@example.com",
		Type:           models.BounceTypeHard,
		Source:         "receiver-b",
		ReportID:       "report-two",
		ReportIdentity: "shared-mailbox",
		CreatedAt:      baseTime.Add(time.Minute),
		Meta:           []byte(`{"diagnostic":"550 5.1.1 second report"}`),
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if err := m1.Record(event1); err != nil {
			t.Errorf("m1 record: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		if err := m2.Record(event2); err != nil {
			t.Errorf("m2 record: %v", err)
		}
	}()
	wg.Wait()

	m1.WaitIdle()
	m2.WaitIdle()

	if n, count, status := store.snapshot(); n != 2 || count != 2 || status != "blocklisted" {
		t.Fatalf("after distinct events: events=%d count=%d status=%q; want 2/2/blocklisted", n, count, status)
	}

	// Both independent instances redeliver the same two reports. The report-scoped
	// keys must suppress duplicates while preserving the two distinct events.
	if err := m1.Record(event1); err != nil {
		t.Fatal(err)
	}
	if err := m2.Record(event2); err != nil {
		t.Fatal(err)
	}
	m1.WaitIdle()
	m2.WaitIdle()

	if n, count, status := store.snapshot(); n != 2 || count != 2 || status != "blocklisted" {
		t.Fatalf("after duplicate delivery: events=%d count=%d status=%q; want 2/2/blocklisted", n, count, status)
	}
}

func TestUID75631ManagerBurstThreeRoundsPerformanceAndCompleteness(t *testing.T) {
	const (
		rounds    = 3
		perRound  = 600
		diagBytes = 64 << 10
		workers   = 8
	)

	var (
		mu            sync.Mutex
		savedKeys     = make(map[string]int)
		current       atomic.Int32
		maxConcurrent atomic.Int32
	)

	cb := func(b models.Bounce) error {
		cur := current.Add(1)
		for {
			old := maxConcurrent.Load()
			if cur <= old || maxConcurrent.CompareAndSwap(old, cur) {
				break
			}
		}
		defer current.Add(-1)

		// Every commit pays the modeled 10ms write latency. Eight manager lanes
		// allow the burst to drain in roughly 0.75s per 600-event round.
		time.Sleep(10 * time.Millisecond)

		if len(b.Meta) != diagBytes {
			return fmt.Errorf("diagnostic size = %d, want %d", len(b.Meta), diagBytes)
		}
		sum := sha256.Sum256(b.Meta)
		mu.Lock()
		savedKeys[b.EventIdentityKey()] = len(sum)
		mu.Unlock()
		return nil
	}

	m, err := bounce.New(bounce.Opt{
		WorkerCount:          workers,
		QueueSize:            16,
		RetryInitialInterval: time.Millisecond,
		RecordBounceCB:       cb,
	}, nil, uid75631DiscardLogger())
	if err != nil {
		t.Fatal(err)
	}
	go m.Run()

	start := time.Now()
	for round := 0; round < rounds; round++ {
		for i := 0; i < perRound; i++ {
			meta := make([]byte, diagBytes)
			// Fill with deterministic content. Index/report identity already
			// makes events distinct; the payload remains exactly 64 KiB.
			for j := range meta {
				meta[j] = byte('A' + (i+j)%26)
			}

			b := models.Bounce{
				Email:          fmt.Sprintf("burst-%d-%04d@example.com", round, i),
				Type:           models.BounceTypeHard,
				Source:         "burst-store",
				ReportID:       fmt.Sprintf("round-%d-report-%04d", round, i),
				ReportIdentity: "burst-acceptance",
				CreatedAt:      time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC).Add(time.Duration(round*perRound+i) * time.Second),
				Meta:           meta,
			}
			if err := m.Record(b); err != nil {
				t.Fatal(err)
			}
		}
		m.WaitIdle()

		mu.Lock()
		got := len(savedKeys)
		mu.Unlock()
		if want := (round + 1) * perRound; got != want {
			t.Fatalf("after round %d: saved %d distinct events, want %d", round+1, got, want)
		}
	}

	elapsed := time.Since(start)
	if elapsed > 12*time.Second {
		t.Fatalf("three rounds took %s; limit is 12s", elapsed)
	}
	if maxConcurrent.Load() > workers {
		t.Fatalf("callback concurrency %d exceeds %d", maxConcurrent.Load(), workers)
	}
	t.Logf("burst completed: events=%d elapsed=%s maxCommitConcurrency=%d", rounds*perRound, elapsed, maxConcurrent.Load())
}

func TestUID75631EventKeyDoesNotCollideSamePersonSameTypeAcrossReports(t *testing.T) {
	base := models.Bounce{
		Email:     "same@example.com",
		Type:      models.BounceTypeSoft,
		Source:    "mailbox",
		CreatedAt: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC),
		Meta:      jsonRaw(`{"diagnostic":"4.2.2"}`),
	}
	b1 := base
	b1.ReportID = "report-A"
	b2 := base
	b2.ReportID = "report-B"
	b2.CreatedAt = base.CreatedAt.Add(time.Hour)
	b2.Meta = jsonRaw(`{"diagnostic":"4.2.2 later"}`)

	if b1.EventIdentityKey() == b2.EventIdentityKey() {
		t.Fatal("distinct reports produced identical event keys")
	}

	// Redelivery of the exact same report event is stable.
	b1Again := b1
	if b1Again.EventIdentityKey() != b1.EventIdentityKey() {
		t.Fatal("same report event produced unstable key")
	}
}

func jsonRaw(s string) []byte {
	return bytes.TrimSpace([]byte(s))
}
