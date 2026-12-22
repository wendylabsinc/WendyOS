package main

import (
	"context"
	"sync"

	"github.com/wendylabsinc/wendy/go/deviceclient"
	"github.com/wendylabsinc/wendy/go/viewer"
)

// Closing a native account interrupts network work without waiting on the UI
// thread. Outstanding store calls must return before releasing the host object.
type accountHandle struct {
	account  *deviceclient.Account
	lifetime context.Context
	stop     context.CancelFunc
	release  func()

	mu    sync.Mutex
	users int
}

func newAccount(settings deviceclient.Settings, store deviceclient.CredentialStore, release func()) reply {
	account, err := deviceclient.NewAccount(settings, store)
	if err != nil {
		release()
		return reply{Error: "invalid"}
	}
	lifetime, stop := context.WithCancel(context.Background())
	return save(&accountHandle{account: account, lifetime: lifetime, stop: stop, release: release, users: 1})
}

func (a *accountHandle) drop() {
	a.mu.Lock()
	a.users--
	last := a.users == 0
	a.mu.Unlock()
	if last {
		a.account.Cancel()
		a.release()
	}
}

func (a *accountHandle) Close() {
	a.stop()
	a.drop()
}

func (a *accountHandle) call(parent context.Context, r request) (response reply) {
	a.mu.Lock()
	if a.lifetime.Err() != nil {
		a.mu.Unlock()
		return reply{Error: "closed"}
	}
	a.users++
	a.mu.Unlock()
	defer a.drop()
	defer func() {
		if a.lifetime.Err() != nil {
			response.discard()
			response = reply{Error: "closed"}
		}
	}()

	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stop := context.AfterFunc(a.lifetime, cancel)
	defer stop()
	if a.lifetime.Err() != nil {
		return reply{Error: "closed"}
	}

	x := a.account
	switch r.Op {
	case "begin":
		u, abort, e := x.BeginAttempt(ctx, r.Email, r.Redirect)
		return reply{URL: u, Error: viewer.Failure(e), cancelLogin: abort}
	case "complete":
		return profileReply(x.Complete(ctx, r.Callback))
	case "restore":
		return profileReply(x.Restore(ctx))
	case "assets":
		rows, e := x.Assets(ctx, r.OnlineOnly)
		return reply{Assets: rows, Error: viewer.Failure(e)}
	case "cancelLogin":
		x.Cancel()
		return reply{}
	case "signOut":
		return reply{Error: viewer.Failure(x.SignOut(ctx))}
	case "connectAccount":
		device, e := viewer.ConnectAccount(ctx, x, r.Asset)
		if e != nil {
			return reply{Error: viewer.Failure(e)}
		}
		return save(device)
	}
	return reply{Error: "invalid"}
}

func profileReply(profile deviceclient.Profile, err error) reply {
	if err != nil {
		return reply{Error: viewer.Failure(err)}
	}
	return reply{Profile: &profile}
}
