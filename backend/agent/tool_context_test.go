package agent

import (
	"context"
	"errors"
	"testing"
)

type failingSessionStore struct {
	Store
	failure error
}

func (s failingSessionStore) UpdateSessionState(context.Context, string, SessionStateUpdate) error {
	return s.failure
}

func TestToolTargetChangesOnlyAfterPersistence(t *testing.T) {
	session := &Session{ID: "session", TestBaseURL: "https://before.invalid", TestAPIKey: "before-secret"}
	failure := errors.New("injected write failure")
	toolContext := &engineToolContext{ctx: t.Context(), session: session, store: failingSessionStore{failure: failure}}
	if err := toolContext.SetTestTarget("https://after.invalid", "after-secret"); !errors.Is(err, failure) {
		t.Fatalf("persistence cause lost: %v", err)
	}
	if baseURL, apiKey := toolContext.TestTarget(); baseURL != "https://before.invalid" || apiKey != "before-secret" {
		t.Fatal("failed save published an uncommitted target")
	}
	storedSession := *session
	store := newFakeStore().seed(&storedSession)
	toolContext.store = store
	if err := toolContext.SetTestTarget("https://after.invalid", ""); err != nil {
		t.Fatal(err)
	}
	if baseURL, apiKey := toolContext.TestTarget(); baseURL != storedSession.TestBaseURL || apiKey != storedSession.TestAPIKey || apiKey != "before-secret" {
		t.Fatal("partial target update did not retain omitted credentials")
	}
}

type cancelCountingCaller struct {
	calls  int
	onCall func()
}

func (c *cancelCountingCaller) Call(ctx context.Context, _ CallRequest, _ StreamCallbacks) (*CallResult, error) {
	c.calls++
	if c.onCall != nil {
		c.onCall()
	}
	return nil, ctx.Err()
}

func TestSummarizeHeadStopsOnContextCancel(t *testing.T) {
	session := &Session{ID: "s1", Settings: Settings{ModelName: "gpt-4o"}}
	head := []conversationTurn{textTurn(RoleUser, "hello")}

	t.Run("pre_canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		caller := &cancelCountingCaller{}
		engine := &Engine{caller: caller}
		if _, err := engine.summarizeHead(ctx, session, head); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if caller.calls != 0 {
			t.Fatalf("pre-canceled summarizeHead invoked caller %d times, want 0", caller.calls)
		}
	})

	t.Run("canceled_during_first_attempt", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		caller := &cancelCountingCaller{onCall: cancel}
		engine := &Engine{caller: caller}
		if _, err := engine.summarizeHead(ctx, session, head); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if caller.calls != 1 {
			t.Fatalf("canceled summarizeHead retried: calls = %d, want 1", caller.calls)
		}
	})
}
