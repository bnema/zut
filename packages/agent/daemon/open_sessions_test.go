package daemon

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/stretchr/testify/mock"

	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
)

func TestSessionOpenedClosesOnFirstSuccessfulCreate(t *testing.T) {
	s := newTestSession(t, "one")
	factory := sessionmocks.NewMockFactory(t)
	factory.EXPECT().Create(mock.Anything, mock.Anything).Return(nil, errors.New("no provider")).Once()
	factory.EXPECT().Create(mock.Anything, mock.Anything).Return(s.h, nil).Once()
	d := New(factory)
	ctx, cancel := context.WithCancel(t.Context())
	ready, done := make(chan struct{}), make(chan error, 1)
	home, sock := t.TempDir(), shortSocket(t)
	go func() { done <- d.Run(ctx, Options{Home: home, SocketPath: sock, Ready: ready}) }()
	defer func() { cancel(); recv(t, done) }()
	recv(t, ready)

	opened := func() bool {
		select {
		case <-d.SessionOpened():
			return true
		default:
			return false
		}
	}
	if _, err := d.create(session.CreateSpec{CWD: "/w"}); err == nil || opened() {
		t.Fatalf("failed create: %v, opened %t", err, opened())
	}
	if _, err := d.create(session.CreateSpec{CWD: "/w"}); err != nil || !opened() {
		t.Fatalf("create: %v, opened %t", err, opened())
	}
}

func TestWithOpenSessionsWaitsForOpeningSession(t *testing.T) {
	s := newTestSession(t, "one")
	opening, release := make(chan struct{}), make(chan struct{})
	factory := sessionmocks.NewMockFactory(t)
	factory.EXPECT().Create(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, session.CreateSpec) (session.Handle, error) {
		close(opening)
		<-release
		return s.h, nil
	}).Once()
	d := New(factory)
	if err := d.WithOpenSessions(func([]string) { t.Error("called before Run") }); !errors.Is(err, ErrStopping) {
		t.Fatalf("before Run: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	ready, done := make(chan struct{}), make(chan error, 1)
	home, sock := t.TempDir(), shortSocket(t)
	go func() { done <- d.Run(ctx, Options{Home: home, SocketPath: sock, Ready: ready}) }()
	defer func() { cancel(); recv(t, done) }()
	recv(t, ready)

	created := make(chan error, 1)
	go func() { _, err := d.create(session.CreateSpec{CWD: "/w"}); created <- err }()
	recv(t, opening)
	listed := make(chan []string, 1)
	go func() {
		if err := d.WithOpenSessions(func(paths []string) {
			// The lifecycle lock is held, so nothing else can open a session.
			if d.opMu.TryLock() {
				d.opMu.Unlock()
				t.Error("a session could open while the callback runs")
			}
			listed <- paths
		}); err != nil {
			t.Error(err)
		}
	}()
	close(release)
	if paths := recv(t, listed); !slices.Contains(paths, normParentPath(s.info.SessionPath)) {
		t.Fatalf("opening session not listed: %v", paths)
	}
	if err := recv(t, created); err != nil {
		t.Fatal(err)
	}
}
