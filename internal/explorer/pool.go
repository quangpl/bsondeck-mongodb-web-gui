package explorer

import (
	"context"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Pool keeps one MongoDB client per configured connection, created lazily on first use.
type Pool struct {
	mu      sync.Mutex
	entries map[string]*poolEntry
}

type poolEntry struct {
	mu      sync.Mutex // serializes connects so concurrent first Gets dial once
	uri     string
	ex      *Explorer
	dropped bool
}

func NewPool() *Pool { return &Pool{entries: map[string]*poolEntry{}} }

// Get returns the explorer for connection id, connecting (or reconnecting when uri changed) as needed.
// Failed connects are not cached, so the next request retries.
func (p *Pool) Get(ctx context.Context, id, uri string) (*Explorer, error) {
	for {
		p.mu.Lock()
		e := p.entries[id]
		if e == nil {
			e = &poolEntry{}
			p.entries[id] = e
		}
		p.mu.Unlock()

		e.mu.Lock()
		if e.dropped { // raced with Drop/Close: start over with a fresh entry
			e.mu.Unlock()
			continue
		}
		if e.ex != nil && e.uri == uri {
			ex := e.ex
			e.mu.Unlock()
			return ex, nil
		}
		if e.ex != nil {
			disconnect(e.ex.Client)
			e.ex, e.uri = nil, ""
		}
		client, err := connect(ctx, uri, 5*time.Second)
		if err != nil {
			e.mu.Unlock()
			return nil, err
		}
		e.ex, e.uri = New(client), uri
		e.mu.Unlock()
		return e.ex, nil
	}
}

// Drop disconnects and forgets connection id; call it when a connection is updated or deleted.
func (p *Pool) Drop(id string) {
	p.mu.Lock()
	e := p.entries[id]
	delete(p.entries, id)
	p.mu.Unlock()
	if e != nil {
		e.close()
	}
}

func (p *Pool) Close(ctx context.Context) {
	p.mu.Lock()
	entries := p.entries
	p.entries = map[string]*poolEntry{}
	p.mu.Unlock()
	var wg sync.WaitGroup
	for _, e := range entries {
		wg.Go(e.close)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (e *poolEntry) close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.dropped = true
	if e.ex != nil {
		disconnect(e.ex.Client)
		e.ex = nil
	}
}

// Probe connects with a throwaway client to check a URI and report server details.
func Probe(ctx context.Context, uri string) (*ServerInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	client, err := connect(ctx, uri, 8*time.Second)
	if err != nil {
		return nil, err
	}
	defer disconnect(client)
	return New(client).ServerInfo(ctx)
}

func connect(ctx context.Context, uri string, selectTimeout time.Duration) (*mongo.Client, error) {
	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetServerSelectionTimeout(selectTimeout).SetAppName("mongoview"))
	if err != nil {
		return nil, err
	}
	if err := client.Ping(ctx, nil); err != nil {
		disconnect(client)
		return nil, err
	}
	return client, nil
}

func disconnect(c *mongo.Client) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = c.Disconnect(ctx)
}
