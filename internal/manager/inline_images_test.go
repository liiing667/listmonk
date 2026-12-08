package manager

import (
	"bytes"
	"errors"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/knadh/listmonk/models"
)

type inlineImageStore struct {
	mu        sync.Mutex
	blobs     map[string][]byte
	urls      map[string]string
	blobCalls map[string]int
	urlCalls  map[string]int
}

func newInlineImageStore() *inlineImageStore {
	return &inlineImageStore{
		blobs:     make(map[string][]byte),
		urls:      make(map[string]string),
		blobCalls: make(map[string]int),
		urlCalls:  make(map[string]int),
	}
}

func (s *inlineImageStore) NextCampaigns(_ []int64, _ []int64, _ []int64) ([]*models.Campaign, error) {
	return nil, nil
}

func (s *inlineImageStore) NextSubscribers(_ int, _ int, _ int) ([]models.Subscriber, error) {
	return nil, nil
}

func (s *inlineImageStore) GetCampaign(_ int) (*models.Campaign, error) { return nil, nil }

func (s *inlineImageStore) GetAttachment(_ int) (models.Attachment, error) {
	return models.Attachment{}, nil
}

func (s *inlineImageStore) GetInlineAttachmentByFilename(filename string) (models.Attachment, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.blobCalls[filename]++
	b := s.blobs[filename]
	if b == nil {
		return models.Attachment{}, "", errors.New("media not found: " + filename)
	}
	cid := MakeContentID(filename)
	return models.Attachment{
		Name:     filename,
		Content:  b,
		Header:   MakeInlineAttachmentHeader(filename, "", "image/png", cid),
		IsInline: true,
	}, cid, nil
}

func (s *inlineImageStore) GetMediaURLByFilename(filename string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.urlCalls[filename]++
	u := s.urls[filename]
	if u == "" {
		return "", errors.New("media URL not found: " + filename)
	}
	return u, nil
}

func (s *inlineImageStore) UpdateCampaignStatus(_ int, _ string) error { return nil }
func (s *inlineImageStore) UpdateCampaignCounts(_ int, _, _ int, _ int) error {
	return nil
}
func (s *inlineImageStore) CreateLink(_ string) (string, error) { return "", nil }
func (s *inlineImageStore) BlocklistSubscriber(_ int64) error   { return nil }
func (s *inlineImageStore) DeleteSubscriber(_ int64) error      { return nil }

func TestLoadInlineImagesDeduplicatesQueryVariantsAcrossBodyAndTemplate(t *testing.T) {
	const bigName = "same-8MiB.png"
	const otherName = "other-image.png"

	big := bytes.Repeat([]byte("0123456789ABCDEF"), (8<<20)/16)
	other := []byte("distinct-image-bytes")

	store := newInlineImageStore()
	store.blobs[bigName] = big
	store.blobs[otherName] = other

	var body strings.Builder
	for i := 0; i < 12; i++ {
		query := []string{"v=1", "utm=email", "size=large", "cache=0", "r=1", "r=2", "x=a&y=b", "z=%24", "q=10", "ref=body", "n=11", "last=12"}[i]
		body.WriteString(`<img data-embed="true" src="https://media.example.test/uploads/` + bigName + `?` + query + `">`)
	}

	var template strings.Builder
	for i := 0; i < 4; i++ {
		template.WriteString(`<img data-embed src="/uploads/` + bigName + `?template=` + string(rune('a'+i)) + `">`)
	}
	template.WriteString(`<img data-embed src="/uploads/` + otherName + `?from=template">`)

	m := New(Config{}, store, nil, nil, nil)
	camp := &models.Campaign{
		ContentType:  models.CampaignContentTypeHTML,
		Body:         body.String(),
		TemplateBody: template.String(),
	}

	if err := m.LoadInlineImages(camp); err != nil {
		t.Fatalf("LoadInlineImages failed: %v", err)
	}

	bigCID := MakeContentID(bigName)
	otherCID := MakeContentID(otherName)
	combined := camp.Body + camp.TemplateBody
	if got := strings.Count(combined, `src="cid:`+bigCID+`"`); got != 16 {
		t.Fatalf("big image cid references = %d, want 16; body=%s template=%s", got, camp.Body, camp.TemplateBody)
	}
	if got := strings.Count(combined, `src="cid:`+otherCID+`"`); got != 1 {
		t.Fatalf("other image cid references = %d, want 1", got)
	}
	if strings.Contains(combined, "?v=1") || strings.Contains(combined, "?template=") {
		t.Fatalf("original query-bearing media URLs were not rewritten: %s", combined)
	}

	if len(camp.Attachments) != 2 {
		t.Fatalf("attachments = %d, want exactly 2 unique embedded parts: %+v", len(camp.Attachments), camp.Attachments)
	}

	byName := make(map[string]models.Attachment, len(camp.Attachments))
	for _, a := range camp.Attachments {
		if !a.IsInline {
			t.Fatalf("attachment %q is not inline", a.Name)
		}
		byName[a.Name] = a
	}

	gotBig, ok := byName[bigName]
	if !ok {
		t.Fatalf("missing big attachment: %v", camp.Attachments)
	}
	if !bytes.Equal(gotBig.Content, big) {
		t.Fatalf("big attachment bytes changed: got %d bytes, want %d", len(gotBig.Content), len(big))
	}
	if gotBig.Header.Get("Content-ID") != "<"+bigCID+">" {
		t.Fatalf("big Content-ID header = %q, want <%s>", gotBig.Header.Get("Content-ID"), bigCID)
	}

	gotOther := byName[otherName]
	if !bytes.Equal(gotOther.Content, other) {
		t.Fatalf("other attachment bytes = %q, want %q", gotOther.Content, other)
	}

	store.mu.Lock()
	defer store.mu.Unlock()
	if store.blobCalls[bigName] != 1 {
		t.Fatalf("big image blob loaded %d times, want 1", store.blobCalls[bigName])
	}
	if store.blobCalls[otherName] != 1 {
		t.Fatalf("other image blob loaded %d times, want 1", store.blobCalls[otherName])
	}
}

func TestApplyArchiveImagesPreservesDollarFilenamesAndCachesByFilename(t *testing.T) {
	const name = "price$tag.png"
	store := newInlineImageStore()
	store.urls[name] = "http://archive.example/uploads/" + name

	m := New(Config{}, store, nil, nil, nil)
	camp := &models.Campaign{
		ContentType:  models.CampaignContentTypeHTML,
		Body:         `<img data-embed src="/uploads/` + name + `?utm_campaign=body">`,
		TemplateBody: `<img data-embed src="/uploads/` + name + `?utm_campaign=template">`,
	}

	m.ApplyArchiveImages(camp)

	want := `src="http://archive.example/uploads/` + name + `"`
	if !strings.Contains(camp.Body, want) {
		t.Fatalf("body archive link mangled: %s", camp.Body)
	}
	if !strings.Contains(camp.TemplateBody, want) {
		t.Fatalf("template archive link mangled: %s", camp.TemplateBody)
	}
	if strings.Contains(camp.Body, "price.png") || strings.Contains(camp.TemplateBody, "price.png") {
		t.Fatalf("dollar sequence was interpreted as a regex replacement variable: %s %s", camp.Body, camp.TemplateBody)
	}

	store.mu.Lock()
	defer store.mu.Unlock()
	if store.urlCalls[name] != 1 {
		t.Fatalf("archive URL lookup called %d times, want 1", store.urlCalls[name])
	}
}

func TestApplyInlineImagesPreparationBounds(t *testing.T) {
	const name = "prepared-8MiB.png"
	payload := bytes.Repeat([]byte("ABCDEFGH01234567"), (8<<20)/16)
	store := &boundedInlineStore{
		inlineImageStore: newInlineImageStore(),
		payload:          payload,
	}

	var refs strings.Builder
	for i := 0; i < 16; i++ {
		refs.WriteString(`<img data-embed src="/uploads/` + name + `?ref=` + string(rune('a'+i%26)) + `">`)
	}
	body := refs.String()

	m := New(Config{}, store, nil, nil, nil)
	for round := 0; round < 3; round++ {
		runtime.GC()
		debug.FreeOSMemory()

		var before runtime.MemStats
		runtime.ReadMemStats(&before)

		var peakHeap uint64
		stopSampler := make(chan struct{})
		var sampler sync.WaitGroup
		sampler.Add(1)
		go func() {
			defer sampler.Done()
			var stats runtime.MemStats
			for {
				select {
				case <-stopSampler:
					return
				default:
					runtime.ReadMemStats(&stats)
					if stats.HeapAlloc > peakHeap {
						peakHeap = stats.HeapAlloc
					}
					time.Sleep(time.Millisecond)
				}
			}
		}()

		start := time.Now()
		out, atts := m.ApplyInlineImages(body)
		elapsed := time.Since(start)

		close(stopSampler)
		sampler.Wait()

		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		if after.HeapAlloc > peakHeap {
			peakHeap = after.HeapAlloc
		}
		extraHeap := int64(peakHeap) - int64(before.HeapAlloc)
		if extraHeap < 0 {
			extraHeap = 0
		}
		t.Logf("round %d: %s, extra peak heap %.2f MiB", round+1, elapsed, float64(extraHeap)/(1<<20))

		if elapsed > 500*time.Millisecond {
			t.Fatalf("round %d preparation took %v, want <= 500ms", round+1, elapsed)
		}
		if extraHeap > 24<<20 {
			t.Fatalf("round %d extra peak heap = %d bytes, want <= 24 MiB", round+1, extraHeap)
		}
		if len(atts) != 1 || len(atts[0].Content) != len(payload) {
			t.Fatalf("round %d got %d attachments", round+1, len(atts))
		}
		if strings.Count(out, `src="cid:`+MakeContentID(name)+`"`) != 16 {
			t.Fatalf("round %d did not rewrite all 16 references", round+1)
		}
	}
}

// boundedInlineStore returns a fresh 8 MiB byte slice on each lookup, matching
// the heap cost of reading an original media blob from disk.
type boundedInlineStore struct {
	*inlineImageStore
	payload []byte
}

func (s *boundedInlineStore) GetInlineAttachmentByFilename(filename string) (models.Attachment, string, error) {
	content := bytes.Clone(s.payload)
	cid := MakeContentID(filename)
	return models.Attachment{
		Name:     filename,
		Content:  content,
		Header:   MakeInlineAttachmentHeader(filename, "", "image/png", cid),
		IsInline: true,
	}, cid, nil
}
