package core

import (
	"context"
	"sync"
	"testing"
	"time"
)

// askqExpiryPlatform is a platform that can render ask-question cards and
// retire them, recording both so the expiry path is observable.
type askqExpiryPlatform struct {
	*stubPlatformEngine
	em      sync.Mutex
	cards   int
	expired []string
}

func (p *askqExpiryPlatform) SendAskQuestionCard(context.Context, any, AskQuestionCardTexts, UserQuestion, int) error {
	p.em.Lock()
	p.cards++
	p.em.Unlock()
	return nil
}

func (p *askqExpiryPlatform) ExpireAskQuestionCard(_ context.Context, _ any, notice string) error {
	p.em.Lock()
	p.expired = append(p.expired, notice)
	p.em.Unlock()
	return nil
}

func (p *askqExpiryPlatform) snapshot() (int, []string) {
	p.em.Lock()
	defer p.em.Unlock()
	return p.cards, append([]string(nil), p.expired...)
}

// answerResults copies the recorded AskUserQuestion responses.
func (s *askqJourneySession) answerResults() []PermissionResult {
	s.answerMu.Lock()
	defer s.answerMu.Unlock()
	return append([]PermissionResult(nil), s.answers...)
}

func waitUntil(t *testing.T, reason string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", reason)
}

func sentContains(sent []string, want string) bool {
	for _, s := range sent {
		if s == want {
			return true
		}
	}
	return false
}

// newAskqExpiryEnv starts a turn and returns helpers to drive a pending
// AskUserQuestion. timeout overrides the production 30-minute window.
func newAskqExpiryEnv(t *testing.T, timeout time.Duration) (*Engine, *askqExpiryPlatform, *askqJourneySession, func(string)) {
	t.Helper()
	p := &askqExpiryPlatform{stubPlatformEngine: &stubPlatformEngine{n: "test"}}
	session := &askqJourneySession{
		receiptAgentSession: &receiptAgentSession{queuingAgentSession: newQueuingSession("askq-expiry")},
	}
	e := NewEngine("askq-expiry", &askqJourneyAgent{session: session}, []Platform{p},
		t.TempDir()+"/sessions.json", LangEnglish)
	e.askQuestionTimeout = timeout
	t.Cleanup(func() { _ = e.Stop() })

	send := func(content string) {
		e.ReceiveMessage(p, &Message{
			SessionKey: "test:asker", Platform: "test", UserID: "asker", UserName: "asker",
			MessageID: "m-" + content, Content: content, ReplyCtx: "ctx",
		})
	}
	send("do the task")
	waitUntil(t, "task sent to agent", 3*time.Second, func() bool { return len(session.prompts()) == 1 })
	return e, p, session, send
}

func pushAskQuestion(session *askqJourneySession, requestID string) {
	session.events <- Event{
		Type: EventPermissionRequest, RequestID: requestID, ToolName: "AskUserQuestion",
		ToolInputRaw: map[string]any{}, Questions: testQuestions(),
	}
}

// ① An unanswered prompt expires: the platform retires the card, the chat gets
// the localized notice, and the turn is unblocked with a deny — never with a
// fabricated answer.
func TestAskQuestionCardExpiresWhenUnanswered(t *testing.T) {
	e, p, session, _ := newAskqExpiryEnv(t, 60*time.Millisecond)
	pushAskQuestion(session, "req-expire")
	waitUntil(t, "ask-question card sent", 3*time.Second, func() bool {
		cards, _ := p.snapshot()
		return cards == 1
	})
	waitUntil(t, "card retired", 3*time.Second, func() bool {
		_, expired := p.snapshot()
		return len(expired) == 1
	})
	notice := e.i18n.T(MsgAskqCardTimeout)
	waitUntil(t, "expiry notice sent to chat", 3*time.Second, func() bool {
		return sentContains(p.getSent(), notice)
	})
	if _, expired := p.snapshot(); expired[0] != notice {
		t.Fatalf("card retired with notice %q, want %q", expired[0], notice)
	}

	waitUntil(t, "expiry response sent to agent", 3*time.Second, func() bool {
		return session.answerCount() == 1
	})
	ans := session.answerResults()[0]
	if ans.Behavior != "deny" {
		t.Fatalf("expiry response behavior = %q, want deny", ans.Behavior)
	}
	if ans.UpdatedInput != nil {
		t.Fatalf("expiry fabricated an answer: UpdatedInput = %v", ans.UpdatedInput)
	}
	if ans.Message == "" {
		t.Fatal("expiry response should explain that the question was never answered")
	}
}

// ② A click on the retired card is stale: it must not reach the agent and must
// not resolve the pending permission a second time.
func TestAskQuestionLateClickAfterExpiryIsStale(t *testing.T) {
	e, p, session, send := newAskqExpiryEnv(t, 60*time.Millisecond)
	pushAskQuestion(session, "req-late")
	waitUntil(t, "card retired", 3*time.Second, func() bool {
		_, expired := p.snapshot()
		return len(expired) == 1 && session.answerCount() == 1
	})

	send("askq:0:2")
	waitUntil(t, "stale-question notice", 3*time.Second, func() bool {
		return sentContains(p.getSent(), e.i18n.T(MsgAskQuestionStale))
	})
	// Give a duplicate RespondPermission a chance to show up before asserting.
	time.Sleep(50 * time.Millisecond)
	if n := session.answerCount(); n != 1 {
		t.Fatalf("late click produced %d permission responses, want 1 (expiry only)", n)
	}
	if _, expired := p.snapshot(); len(expired) != 1 {
		t.Fatalf("late click re-ran expiry: expired calls = %d, want 1", len(expired))
	}
}

// ③ Answering before the window closes cancels the expiry: no retired card,
// no extra chat notice, no duplicate permission response.
func TestAskQuestionAnsweredBeforeExpiryDoesNotExpire(t *testing.T) {
	e, p, session, send := newAskqExpiryEnv(t, 250*time.Millisecond)
	pushAskQuestion(session, "req-answered")
	waitUntil(t, "ask-question card sent", 3*time.Second, func() bool {
		cards, _ := p.snapshot()
		return cards == 1
	})

	send("PostgreSQL please")
	waitUntil(t, "answer sent to agent", 3*time.Second, func() bool {
		return session.answerCount() == 1
	})
	// Sleep well past the window: the watcher must already have returned.
	time.Sleep(600 * time.Millisecond)

	if _, expired := p.snapshot(); len(expired) != 0 {
		t.Fatalf("answered prompt was expired anyway: %v", expired)
	}
	if sentContains(p.getSent(), e.i18n.T(MsgAskqCardTimeout)) {
		t.Fatal("answered prompt still received the expiry notice")
	}
	if n := session.answerCount(); n != 1 {
		t.Fatalf("permission responses = %d, want 1 (the answer only)", n)
	}
	if got := session.answerResults()[0].Behavior; got != "allow" {
		t.Fatalf("answer behavior = %q, want allow", got)
	}
}
