package smtpd

import (
	"context"
	"fmt"
	"sync"

	"github.com/wetransform-os/smtp-bridge/internal/bridge"
)

type fakeCred struct{ user string }

func (c fakeCred) Fingerprint() string { return "fp-" + c.user }

// fakeBackend implements bridge.Backend for the server tests. It accepts user
// "u" with password "p", records every message it is asked to send, and
// returns the result of script (default: id "fake-<n>", status 202). When
// block is set, Send signals entered and waits for block to be closed.
type fakeBackend struct {
	limits bridge.Limits

	mu      sync.Mutex
	script  func(n int) (bridge.Result, error)
	block   chan struct{}
	entered chan struct{}
	msgs    []*bridge.Message
	creds   []bridge.Credential
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		limits:  bridge.Limits{MaxRecipients: 50, MaxMessageBytes: 1 << 20},
		entered: make(chan struct{}, 16),
	}
}

func (f *fakeBackend) Name() string          { return "fake" }
func (f *fakeBackend) Limits() bridge.Limits { return f.limits }

func (f *fakeBackend) Authenticate(username, password string) (bridge.Credential, error) {
	if username != "u" || password != "p" {
		return nil, bridge.ErrBadCredentials
	}
	return fakeCred{user: username}, nil
}

func (f *fakeBackend) Send(_ context.Context, cred bridge.Credential, msg *bridge.Message) (bridge.Result, error) {
	f.mu.Lock()
	f.msgs = append(f.msgs, msg)
	f.creds = append(f.creds, cred)
	n := len(f.msgs)
	script, block := f.script, f.block
	f.mu.Unlock()

	if block != nil {
		f.entered <- struct{}{}
		<-block
	}
	if script != nil {
		return script(n)
	}
	return bridge.Result{MessageID: fmt.Sprintf("fake-%d", n), Status: 202}, nil
}

// setScript replaces the scripted result.
func (f *fakeBackend) setScript(s func(n int) (bridge.Result, error)) {
	f.mu.Lock()
	f.script = s
	f.mu.Unlock()
}

// setBlock makes every following Send wait until the returned channel is
// closed.
func (f *fakeBackend) setBlock() chan struct{} {
	ch := make(chan struct{})
	f.mu.Lock()
	f.block = ch
	f.mu.Unlock()
	return ch
}

func (f *fakeBackend) messages() []*bridge.Message {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*bridge.Message(nil), f.msgs...)
}

func (f *fakeBackend) credentials() []bridge.Credential {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]bridge.Credential(nil), f.creds...)
}
