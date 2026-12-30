package main

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/flanksource/commons-db/plugin"
	"github.com/google/uuid"

	"github.com/flanksource/incident-commander/clientcmd"
	"github.com/flanksource/incident-commander/clientcmd/mccontext"
)

// loginCheckTimeout is how long a server has to say whether a login works. A
// person is waiting on the answer.
const loginCheckTimeout = 15 * time.Second

type signInStatus struct {
	State   string `json:"state"`
	User    string `json:"user,omitempty"`
	Message string `json:"message,omitempty"`
	Command string `json:"command,omitempty"`
}

type startedSignIn struct {
	ID        string    `json:"id"`
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// signIn is a login a person is asked to finish.
type signIn struct {
	startedSignIn
	server string
	// done is closed once problem is final.
	done    chan struct{}
	problem error
}

func (s *signIn) finished() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// signIns are the latest login started for each context.
type signIns struct {
	mu      sync.Mutex
	pending map[string]*signIn
}

type signInRequest struct {
	Ref string `json:"ref"`
	ID  string `json:"id"`
}

// answer is false for a method that is not a sign-in's.
func (s *signIns) answer(ctx context.Context, method string, params json.RawMessage) (answer any, err error, asked bool) {
	respond, asked := map[string]func(context.Context, mccontext.MCContext, string) (any, error){
		"signin/status": s.status, "signin/start": s.start, "signin/poll": s.poll,
	}[method]
	if !asked {
		return nil, nil, false
	}
	answer, err = plugin.With(params, func(request signInRequest) (any, error) {
		server, err := referredServer(request.Ref)
		if err != nil {
			return nil, err
		}
		return respond(ctx, server, request.ID)
	})
	return answer, err, true
}

func (s *signIns) status(ctx context.Context, server mccontext.MCContext, _ string) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, loginCheckTimeout)
	defer cancel()
	state, user, problem := clientcmd.CheckLogin(ctx, &server)
	switch state {
	case clientcmd.LoginWorks:
		return signInStatus{State: "signed_in", User: user}, nil
	case clientcmd.LoginRequired:
		return signInStatus{State: "required", Message: problem, Command: "faro " + server.LoginCommand()}, nil
	default:
		return signInStatus{State: "unknown", Message: problem, Command: "faro " + server.LoginCommand()}, nil
	}
}

// start answers the login already waiting for the context, if there is one, so
// that two pages asking do not each make one.
func (s *signIns) start(_ context.Context, server mccontext.MCContext, _ string) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if waiting := s.pending[server.Name]; waiting != nil && waiting.server == server.Server && !waiting.finished() {
		return waiting.startedSignIn, nil
	}
	login, err := clientcmd.StartContextLogin(server.Server)
	if err != nil {
		return nil, plugin.Refuse(plugin.ReasonUnavailable, "%s", err)
	}
	started := &signIn{server: server.Server, startedSignIn: startedSignIn{ID: uuid.NewString(), URL: login.URL, ExpiresAt: login.ExpiresAt}, done: make(chan struct{})}
	s.pending[server.Name] = started
	go func() {
		defer close(started.done)
		tokens, endpoints, err := login.Wait(context.Background())
		if err == nil {
			err = clientcmd.SaveContextLogin(server.Name, server.Server, tokens, endpoints)
		}
		started.problem = err
	}()
	return started.startedSignIn, nil
}

func (s *signIns) poll(_ context.Context, server mccontext.MCContext, id string) (any, error) {
	s.mu.Lock()
	waiting := s.pending[server.Name]
	s.mu.Unlock()
	switch {
	case waiting == nil || waiting.ID != id:
		return nil, plugin.Refuse(plugin.ReasonNotFound, "there is no sign-in %q for %s", id, server.Name)
	case !waiting.finished():
		return signInStatus{State: "pending"}, nil
	case waiting.problem != nil:
		return signInStatus{State: "failed", Message: waiting.problem.Error(), Command: "faro " + server.LoginCommand()}, nil
	}
	return signInStatus{State: "signed_in"}, nil
}
