package lsp

import (
	"context"
	"io/fs"
	"os"
	"time"
)

const (
	// A server that dies sooner than this after starting counts against
	// maxEarlyDeaths; after that many in a row it is not restarted.
	earlyDeath     = time.Minute
	maxEarlyDeaths = 3
)

// retireDead drops a cached client whose server is gone, so the next call
// starts a new one. The open documents are remembered for it.
func (m *Manager) retireDead(ws *workspace, id string) {
	m.mu.Lock()
	client := ws.clients[id]
	if client == nil || !client.dead() {
		m.mu.Unlock()
		return
	}
	done := make(chan struct{})
	ws.starting[id] = done
	ws.retiring[client] = true
	if ws.reopen[id] == nil {
		ws.reopen[id] = make(map[string]bool)
	}
	for path := range ws.opened[id] {
		ws.reopen[id][path] = true
	}
	if time.Since(ws.started[id]) < earlyDeath {
		ws.crashes[id]++
	} else {
		ws.crashes[id] = 0
	}
	delete(ws.clients, id)
	delete(ws.usage, id)
	delete(ws.opened, id)
	delete(ws.diagnostics, id)
	ws.statuses[id] = "stopped"
	ws.errors[id] = client.processError().Error()
	m.mu.Unlock()
	_ = client.Close()
	m.mu.Lock()
	delete(ws.retiring, client)
	delete(ws.starting, id)
	close(done)
	m.mu.Unlock()
}

// resend opens on a replacement server the documents its predecessor had.
// What ctx leaves unsent is sent by a later call.
func (m *Manager) resend(ctx context.Context, ws *workspace, spec ServerConfig, client *Client) {
	m.mu.Lock()
	paths := make([]string, 0, len(ws.reopen[spec.ID]))
	for path := range ws.reopen[spec.ID] {
		paths = append(paths, path)
	}
	m.mu.Unlock()
	for _, path := range paths {
		if ctx.Err() != nil || client.dead() {
			return
		}
		// Opening a pipe or device could block past any cancellation.
		var text []byte
		info, err := os.Stat(path)
		blocks := err == nil && info.Mode()&(fs.ModeNamedPipe|fs.ModeSocket|fs.ModeDevice) != 0
		if err == nil && !blocks {
			text, err = os.ReadFile(path)
		}
		if err != nil || blocks {
			m.mu.Lock()
			delete(ws.reopen[spec.ID], path)
			m.mu.Unlock()
			continue
		}
		_ = m.syncDocument(ctx, ws, spec, client, path, text)
	}
}

// ensureClient returns a leased client. Every successful caller must release
// it after its last use, including notifications and diagnostic waits.
func (m *Manager) releaseClient(ws *workspace, id string, client *Client) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ws.clients[id] == client {
		usage := ws.usage[id]
		usage.inUse--
		usage.lastUsed = time.Now()
	}
}

func (m *Manager) acquireCachedClient(ws *workspace, id string) *Client {
	m.retireDead(ws, id)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.workspaces[ws.cwd] != ws {
		return nil
	}
	client := ws.clients[id]
	if client != nil {
		ws.usage[id].inUse++
	}
	return client
}

// startSweeperLocked starts at most one worker, lazily on the first server.
func (m *Manager) startSweeperLocked() {
	if m.sweepStop != nil {
		return
	}
	m.sweepStop = make(chan struct{})
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case now := <-ticker.C:
				m.sweepIdle(now)
			case <-m.sweepStop:
				return
			}
		}
	}()
}

// sweepIdle accepts an explicit time so expiry tests need no sleeps or clock
// replacement. Retire under the same lock as acquisition; close outside it
// because server callbacks need the manager lock. Keep a starting barrier
// until Close completes so a replacement cannot overlap the retiring server.
func (m *Manager) sweepIdle(now time.Time) {
	type retired struct {
		ws     *workspace
		id     string
		client *Client
		done   chan struct{}
	}
	var closing []retired
	type key struct {
		ws *workspace
		id string
	}
	var cached []key
	m.mu.Lock()
	for _, ws := range m.workspaces {
		for id := range ws.clients {
			cached = append(cached, key{ws, id})
		}
	}
	m.mu.Unlock()
	// A dead server is retired even while failing calls keep it in use.
	for _, k := range cached {
		m.retireDead(k.ws, k.id)
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	for _, ws := range m.workspaces {
		for id, client := range ws.clients {
			usage := ws.usage[id]
			seconds := ws.config.Servers[id].IdleTimeoutSeconds
			if seconds < 0 || usage.inUse != 0 {
				continue
			}
			if seconds == 0 {
				seconds = 300
			}
			if now.Sub(usage.lastUsed).Seconds() < float64(seconds) {
				continue
			}
			done := make(chan struct{})
			ws.starting[id] = done
			ws.retiring[client] = true
			if now.Sub(ws.started[id]) >= earlyDeath {
				delete(ws.crashes, id)
			}
			delete(ws.clients, id)
			delete(ws.usage, id)
			delete(ws.opened, id)
			ws.statuses[id] = "stopping"
			closing = append(closing, retired{ws, id, client, done})
		}
	}
	m.mu.Unlock()
	for _, value := range closing {
		_ = value.client.Close()
		m.mu.Lock()
		delete(value.ws.retiring, value.client)
		delete(value.ws.diagnostics, value.id)
		delete(value.ws.errors, value.id)
		delete(value.ws.starting, value.id)
		value.ws.statuses[value.id] = "stopped"
		close(value.done)
		m.mu.Unlock()
	}
}
