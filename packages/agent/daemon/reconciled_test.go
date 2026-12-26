package daemon

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/mock"

	"github.com/bnema/zut/packages/agent/internal/flock"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/bnema/zut/packages/agent/session/sessiontest"
)

// reconcilingSession composes the generated doubles of a handle and of its
// optional Reconciler.
type reconcilingSession struct {
	*sessiontest.Handle
	*mockReconciler
}

// A session that was built but never registered does not provide the channel.
func TestReconciledComesFromTheRegisteredSession(t *testing.T) {
	rejected, registered := newTestSession(t, "rejected"), newTestSession(t, "registered")
	held, err := flock.TryLock(rejected.info.SessionPath + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	other, own := make(chan struct{}), make(chan struct{})
	close(other)
	reconciler := func(ch <-chan struct{}) *mockReconciler {
		r := newMockReconciler(t)
		r.EXPECT().Reconciled().Return(ch).Maybe()
		return r
	}
	factory := sessionmocks.NewMockFactory(t)
	factory.EXPECT().Create(mock.Anything, mock.Anything).Return(reconcilingSession{rejected.h, reconciler(other)}, nil).Once()
	factory.EXPECT().Create(mock.Anything, mock.Anything).Return(reconcilingSession{registered.h, reconciler(own)}, nil).Once()
	d := New(factory)
	ctx, cancel := context.WithCancel(t.Context())
	ready, stopped := make(chan struct{}), make(chan error, 1)
	opts := Options{Home: t.TempDir(), SocketPath: shortSocket(t), Ready: ready}
	go func() { stopped <- d.Run(ctx, opts) }()
	defer func() { cancel(); recv(t, stopped) }()
	recv(t, ready)

	before := d.Generation()
	if _, err := d.create(session.CreateSpec{CWD: filepath.Dir(rejected.info.SessionPath)}); err == nil {
		t.Fatal("create succeeded with a locked transcript")
	}
	if _, err := d.create(session.CreateSpec{CWD: "/w"}); err != nil {
		t.Fatal(err)
	}
	if d.Generation() == before {
		t.Fatal("generation did not move")
	}
	recv(t, d.SessionOpened())
	var want <-chan struct{} = own
	if d.Reconciled() != want {
		t.Fatal("not the channel of the registered session")
	}
}
