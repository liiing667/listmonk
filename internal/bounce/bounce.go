package bounce

import (
	"errors"
	"log"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/knadh/listmonk/internal/bounce/mailbox"
	"github.com/knadh/listmonk/internal/bounce/webhooks"
	"github.com/knadh/listmonk/models"
	"github.com/labstack/echo/v5"
)

// Mailbox represents a POP/IMAP mailbox client that can scan messages and pass
// them to a given channel.
type Mailbox interface {
	Scan(limit int, ch chan models.Bounce) error
}

// Opt represents bounce processing options.
type Opt struct {
	MailboxEnabled  bool        `json:"mailbox_enabled"`
	MailboxType     string      `json:"mailbox_type"`
	Mailbox         mailbox.Opt `json:"mailbox"`
	WebhooksEnabled bool        `json:"webhooks_enabled"`
	SES             struct {
		Enabled   bool
		TopicARNs []string
	}
	AzureEnabled            bool   `json:"azure_enabled"`
	AzureSharedSecret       string `json:"azure_shared_secret"`
	AzureSharedSecretHeader string `json:"azure_shared_secret_header"`
	Sendgrid                struct {
		Enabled bool
		Key     string
	}
	Postmark struct {
		Enabled  bool
		Username string
		Password string
	}
	ForwardEmail struct {
		Enabled bool
		Key     string
	}
	Lettermint struct {
		Enabled bool
		Key     string
	}

	// WorkerCount is the number of concurrent storage commit workers. Zero
	// uses the production-safe default of eight lanes.
	WorkerCount int `json:"worker_count"`
	// QueueSize bounds the in-memory accepted-event queue. A small bounded
	// queue applies backpressure and keeps large diagnostic payloads from
	// accumulating in the heap. Zero uses 32.
	QueueSize int `json:"queue_size"`
	// RetryInitialInterval and RetryMaxInterval control transient storage
	// retries. Zero values use fast defaults so a short storage outage is
	// recovered well within the required two-second window.
	RetryInitialInterval time.Duration `json:"retry_initial_interval"`
	RetryMaxInterval     time.Duration `json:"retry_max_interval"`

	RecordBounceCB func(models.Bounce) error
}

// Manager handles e-mail bounces.
type Manager struct {
	queue        chan models.Bounce
	mailbox      Mailbox
	SES          *webhooks.SES
	Azure        *webhooks.Azure
	Sendgrid     *webhooks.Sendgrid
	Postmark     *webhooks.Postmark
	Forwardemail *webhooks.Forwardemail
	Lettermint   *webhooks.Lettermint
	queries      *Queries
	opt          Opt
	log          *log.Logger

	workerWG sync.WaitGroup
	jobWG    sync.WaitGroup
}

// Queries contains the queries.
type Queries struct {
	DB          *sqlx.DB
	RecordQuery *sqlx.Stmt
}

// New returns a new instance of the bounce manager.
func New(opt Opt, q *Queries, lo *log.Logger) (*Manager, error) {
	queueSize := opt.QueueSize
	if queueSize <= 0 {
		queueSize = 32
	}
	workerCount := opt.WorkerCount
	if workerCount <= 0 {
		workerCount = 8
	}
	opt.WorkerCount = workerCount

	m := &Manager{
		opt:     opt,
		queries: q,
		queue:   make(chan models.Bounce, queueSize),
		log:     lo,
	}

	// Is there a mailbox?
	if opt.MailboxEnabled {
		switch opt.MailboxType {
		case "pop":
			m.mailbox = mailbox.NewPOP(opt.Mailbox, lo)
		default:
			return nil, errors.New("unknown bounce mailbox type")
		}
	}

	if opt.WebhooksEnabled {
		if opt.SES.Enabled {
			m.SES = webhooks.NewSES(opt.SES.TopicARNs)
		}
		if opt.AzureEnabled {
			m.Azure = webhooks.NewAzure(opt.AzureSharedSecret, opt.AzureSharedSecretHeader)
		}

		if opt.Sendgrid.Enabled {
			sg, err := webhooks.NewSendgrid(opt.Sendgrid.Key)
			if err != nil {
				lo.Printf("error initializing sendgrid webhooks: %v", err)
			} else {
				m.Sendgrid = sg
			}
		}

		if opt.Postmark.Enabled {
			m.Postmark = webhooks.NewPostmark(opt.Postmark.Username, opt.Postmark.Password)
		}

		if opt.ForwardEmail.Enabled {
			fe := webhooks.NewForwardemail([]byte(opt.ForwardEmail.Key))
			m.Forwardemail = fe
		}

		if opt.Lettermint.Enabled {
			m.Lettermint = webhooks.NewLettermint([]byte(opt.Lettermint.Key))
		}
	}

	return m, nil
}

// Run is a blocking function that listens for bounce events from webhooks and/or mailboxes
// and executes them on the DB.
func (m *Manager) Run() {
	if m.opt.MailboxEnabled {
		go m.runMailboxScanner()
	}

	for i := 0; i < m.opt.WorkerCount; i++ {
		m.workerWG.Add(1)
		go m.worker()
	}
	m.workerWG.Wait()
}

func (m *Manager) worker() {
	defer m.workerWG.Done()

	for b := range m.queue {
		m.processBounce(b)
		m.jobWG.Done()
	}
}

func (m *Manager) processBounce(b models.Bounce) {
	if b.CreatedAt.IsZero() {
		b.CreatedAt = time.Now()
	}

	err := m.persistWithRetry(b)

	// Mailbox scans use an optional acknowledgement to delay POP deletion
	// until the event has reached durable storage (or reached a terminal
	// validation failure that must remain quarantined).
	if b.Ack != nil {
		select {
		case b.Ack <- err:
		default:
		}
	}
}

func (m *Manager) persistWithRetry(b models.Bounce) error {
	if m.opt.RecordBounceCB == nil {
		return errors.New("bounce record callback is not configured")
	}

	initial := m.opt.RetryInitialInterval
	if initial <= 0 {
		initial = 10 * time.Millisecond
	}
	maxInterval := m.opt.RetryMaxInterval
	if maxInterval <= 0 {
		maxInterval = 200 * time.Millisecond
	}

	delay := initial
	for attempt := 1; ; attempt++ {
		err := m.opt.RecordBounceCB(b)
		if err == nil {
			return nil
		}

		// Client/validation errors are deterministic. Retrying them cannot help
		// and would block the report acknowledgement forever. Transient storage
		// errors (including brief DB outages and lock timeouts) are retried.
		if code := echo.StatusCode(err); code >= 400 && code < 500 {
			m.log.Printf("permanent error recording bounce %s (%s): %v", b.EventIdentityKey(), b.Email, err)
			return err
		}

		m.log.Printf("error recording bounce %s (%s) on attempt %d: %v; retrying in %s",
			b.EventIdentityKey(), b.Email, attempt, err, delay)

		select {
		case <-time.After(delay):
		}
		if delay < maxInterval {
			delay *= 2
			if delay > maxInterval {
				delay = maxInterval
			}
		}
	}
}

// runMailboxScanner runs a blocking loop that scans the mailbox at given intervals.
func (m *Manager) runMailboxScanner() {
	for {
		m.log.Printf("scanning bounce mailbox %s", m.opt.Mailbox.Host)

		// The mailbox API delivers through a channel. Forward those events
		// through the same reliable queue used by HTTP webhooks so retries,
		// worker concurrency, and acknowledgements share one implementation.
		ch := make(chan models.Bounce)
		forwardDone := make(chan struct{})
		go func() {
			defer close(forwardDone)
			for b := range ch {
				if err := m.Record(b); err != nil {
					m.log.Printf("error enqueueing scanned bounce: %v", err)
				}
			}
		}()

		err := m.mailbox.Scan(1000, ch)
		close(ch)
		<-forwardDone

		if err != nil {
			m.log.Printf("error scanning bounce mailbox: %v", err)
		}

		time.Sleep(m.opt.Mailbox.ScanInterval)
	}
}

// Record records a new bounce event given the subscriber's email or UUID.
func (m *Manager) Record(b models.Bounce) error {
	if b.CreatedAt.IsZero() {
		b.CreatedAt = time.Now()
	}

	m.jobWG.Add(1)
	m.queue <- b
	return nil
}

// WaitIdle waits until every event accepted by Record has finished processing.
// It is primarily useful for deterministic tests and controlled shutdown.
func (m *Manager) WaitIdle() {
	m.jobWG.Wait()
}
