package explorer

import (
	"context"
	"errors"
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

// poolEntry is one connect attempt and, once it succeeds, its explorer.
type poolEntry struct {
	uri  string
	done chan struct{} // closed when ex and err are set; they never change afterwards
	ex   *Explorer
	err  error
}

func NewPool() *Pool { return &Pool{entries: map[string]*poolEntry{}} }

// Get returns the explorer for connection id, connecting (or reconnecting when uri changed) as needed.
// Concurrent callers share one connect attempt and stop waiting when ctx ends.
// Failed connects are not cached, so the next request retries.
func (p *Pool) Get(ctx context.Context, id, uri string) (*Explorer, error) {
	// Bounded: callers holding the old and the new URI of an edited connection would
	// otherwise keep replacing each other's entry.
	for range 3 {
		p.mu.Lock()
		e := p.entries[id]
		if e == nil || e.uri != uri {
			if e != nil {
				go e.close()
			}
			e = &poolEntry{uri: uri, done: make(chan struct{})}
			p.entries[id] = e
			// Others may wait on this attempt, so it must outlive the caller's ctx.
			go p.dial(context.WithoutCancel(ctx), id, e)
		}
		p.mu.Unlock()

		select {
		case <-e.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if e.err != nil {
			return nil, e.err
		}
		p.mu.Lock()
		current := p.entries[id] == e
		p.mu.Unlock()
		if current { // otherwise it raced with Drop/Close: start over
			return e.ex, nil
		}
	}
	return nil, errors.New("the connection changed while connecting; try again")
}

func (p *Pool) dial(ctx context.Context, id string, e *poolEntry) {
	defer close(e.done)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	client, err := connect(ctx, e.uri, 5*time.Second)
	if err != nil {
		e.err = err
		p.mu.Lock()
		if p.entries[id] == e {
			delete(p.entries, id)
		}
		p.mu.Unlock()
		return
	}
	e.ex = New(client)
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

// close disconnects an entry that has been removed from the pool.
func (e *poolEntry) close() {
	<-e.done
	if e.ex != nil {
		disconnect(e.ex.Client)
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
