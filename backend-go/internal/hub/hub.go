// Package hub holds the immutable in-memory catalog snapshot and independent
// per-kind runtime progress state. Every read API reads with atomic loads: zero SQL, sub-millisecond.
package hub

import (
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// CatalogSnapshot is immutable after publication.
type CatalogSnapshot struct {
	Gen          uint64         `json:"gen"`
	BuiltAt      time.Time      `json:"built_at"`
	LocalCount   int            `json:"local_count"`
	RemoteCount  int            `json:"remote_count"`
	DirStats     map[string]int `json:"dir_stats"`
	UploadQueue  []UploadUnit   `json:"upload_queue"`
	DownloadList []DownloadUnit `json:"download_list"`
	SetupOK      bool           `json:"setup_ok"`
}

type UploadUnit struct {
	ID        int64  `json:"id"`
	Rel       string `json:"rel"`
	Size      int64  `json:"size"`
	AlbumMode string `json:"album_mode"`
	Album     string `json:"album"`
}

type DownloadUnit struct {
	MediaKey string `json:"media_key"`
	Filename string `json:"filename"`
	Size     int64  `json:"size"`
}

// Progress is a small runtime state object (atomically swapped per kind).
type Progress struct {
	Kind         string  `json:"kind"` // index | remote | upload | download
	Phase        string  `json:"phase"`
	Running      bool    `json:"running"`
	Done         int64   `json:"done"`
	Total        int64   `json:"total"`
	BytesDone    int64   `json:"bytes_done"`
	BytesTotal   int64   `json:"bytes_total"`
	Rate         float64 `json:"rate"` // bytes/sec or items/sec
	SpeedBPS     float64 `json:"speed_bps,omitempty"`
	ItemsPerSec  float64 `json:"items_per_sec,omitempty"`
	ETASec       float64 `json:"eta_sec"`
	FoldersDone  int64   `json:"folders_done,omitempty"`
	FoldersTotal int64   `json:"folders_total,omitempty"`
	StartedAt    string  `json:"started_at,omitempty"`
	FinishedAt   string  `json:"finished_at,omitempty"`
	Error        string  `json:"error,omitempty"`
	Cancelable   bool    `json:"cancelable"`
	UpdatedAt    string  `json:"updated_at"`
}

type Hub struct {
	snap atomic.Pointer[CatalogSnapshot]
	live atomic.Pointer[Progress]

	slotsMu sync.RWMutex
	slots   map[string]Progress

	mu      sync.Mutex
	clients map[chan []byte]struct{}
}

func New() *Hub {
	h := &Hub{
		slots:   map[string]Progress{},
		clients: map[chan []byte]struct{}{},
	}
	// Leave BuiltAt zero on a fresh server so empty-DB never pretends to have synced.
	h.snap.Store(&CatalogSnapshot{})
	h.live.Store(&Progress{})
	return h
}

func (h *Hub) Load() *CatalogSnapshot { return h.snap.Load() }

// Store publishes a new snapshot and bumps the generation counter.
func (h *Hub) Store(s *CatalogSnapshot) {
	if s.BuiltAt.IsZero() {
		s.BuiltAt = time.Now()
	}
	h.snap.Store(s)
	h.Broadcast("snapshot", s)
}

// Update returns a copy of the current snapshot with the mutation applied and
// publishes it safely without mutating the old snapshot in place.
func (h *Hub) Update(mutate func(*CatalogSnapshot)) *CatalogSnapshot {
	old := h.snap.Load()
	next := *old
	if mutate != nil {
		mutate(&next)
	}
	next.Gen = old.Gen + 1
	h.snap.Store(&next)
	h.Broadcast("snapshot", &next)
	return &next
}

// Live returns the most relevant active progress (or latest published progress).
func (h *Hub) Live() *Progress {
	h.slotsMu.RLock()
	for _, kind := range []string{"index", "remote", "upload", "download"} {
		if p, ok := h.slots[kind]; ok && p.Running {
			h.slotsMu.RUnlock()
			cp := p
			return &cp
		}
	}
	h.slotsMu.RUnlock()
	return h.live.Load()
}

// ProgressOf returns the isolated progress slot for one task kind (index/remote/upload/download).
func (h *Hub) ProgressOf(kind string) Progress {
	h.slotsMu.RLock()
	p, ok := h.slots[kind]
	h.slotsMu.RUnlock()
	if ok {
		return p
	}
	return Progress{Kind: kind}
}

func (h *Hub) SetProgress(p Progress) {
	nowStr := time.Now().UTC().Format(time.RFC3339)
	if p.UpdatedAt == "" {
		p.UpdatedAt = nowStr
	}
	h.slotsMu.Lock()
	prev := h.slots[p.Kind]
	if p.Running {
		if p.StartedAt == "" {
			if prev.Running && prev.StartedAt != "" {
				p.StartedAt = prev.StartedAt
			} else {
				p.StartedAt = nowStr
			}
		}
		p.FinishedAt = ""
	} else if prev.Running && p.FinishedAt == "" && p.Phase != "error" {
		p.FinishedAt = nowStr
		if p.StartedAt == "" {
			p.StartedAt = prev.StartedAt
		}
	}
	if p.Kind != "" {
		h.slots[p.Kind] = p
	}
	h.slotsMu.Unlock()

	h.live.Store(&p)
	h.Broadcast("progress", p)
}

type event struct {
	Event string `json:"event"`
	Data  any    `json:"data"`
}

func (h *Hub) Broadcast(eventName string, payload any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	h.BroadcastRaw(eventName, raw)
}

func (h *Hub) BroadcastRaw(eventName string, raw []byte) {
	var b strings.Builder
	b.Grow(len(eventName) + len(raw) + 18)
	if eventName != "" {
		b.WriteString("event: ")
		b.WriteString(eventName)
		b.WriteByte('\n')
	}
	b.WriteString("data: ")
	b.Write(raw)
	b.WriteString("\n\n")
	frame := []byte(b.String())

	h.mu.Lock()
	for ch := range h.clients {
		select {
		case ch <- frame:
		default: // slow consumer: drop; client will resync on next live broadcast
		}
	}
	h.mu.Unlock()
}

// ClientCount reports the number of currently connected SSE subscribers.
func (h *Hub) ClientCount() int {
	h.mu.Lock()
	n := len(h.clients)
	h.mu.Unlock()
	return n
}

func (h *Hub) Subscribe() (<-chan []byte, func()) {
	ch := make(chan []byte, 64)
	h.mu.Lock()
	h.clients[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		if _, ok := h.clients[ch]; ok {
			delete(h.clients, ch)
			close(ch)
		}
		h.mu.Unlock()
	}
}
