package feishu

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/chenhg5/cc-connect/core"
	lark "github.com/larksuite/oapi-sdk-go/v3"
)

// newExpiryTestPlatform builds an interactive platform whose API calls hit srv.
func newExpiryTestPlatform(t *testing.T, srv *httptest.Server) *interactivePlatform {
	t.Helper()
	const appID, appSecret = "cli_expiry", "secret"
	return &interactivePlatform{Platform: &Platform{
		platformName:       "feishu",
		domain:             srv.URL,
		appID:              appID,
		appSecret:          appSecret,
		useInteractiveCard: true,
		noReplyToTrigger:   true,
		askq:               newAskqRegistry(),
		client: lark.NewClient(appID, appSecret,
			lark.WithOpenBaseUrl(srv.URL),
			lark.WithHttpClient(srv.Client())),
	}}
}

func TestSendAskQuestionCardSavesMessageID(t *testing.T) {
	var createCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success", "expire": 7200, "tenant_access_token": "tok"})
		case "/open-apis/im/v1/messages":
			createCalls++
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success", "data": map[string]any{"message_id": "om_askq_card"}})
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	ip := newExpiryTestPlatform(t, srv)
	rc := replyContext{chatID: "oc_chat", sessionKey: "feishu:chat:root"}
	if err := ip.SendAskQuestionCard(context.Background(), rc, askqTestTexts(), core.UserQuestion{
		Question: "Which database?", Options: []core.UserQuestionOption{{Label: "PostgreSQL"}},
	}, 0); err != nil {
		t.Fatalf("SendAskQuestionCard: %v", err)
	}
	if createCalls != 1 {
		t.Fatalf("create calls = %d, want 1", createCalls)
	}
	token, ok := ip.askq.pendingToken(rc.sessionKey)
	if !ok {
		t.Fatal("no live ask-question claim after send")
	}
	claim, ok := ip.askq.peek(token)
	if !ok || claim.messageID != "om_askq_card" {
		t.Fatalf("claim messageID = %q (ok=%v), want om_askq_card", claim.messageID, ok)
	}
}

func TestExpireAskQuestionCardPatchesAndInvalidates(t *testing.T) {
	var mu sync.Mutex
	var patchedIDs []string
	var patchedBodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success", "expire": 7200, "tenant_access_token": "tok"})
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/messages/"):
			raw, _ := io.ReadAll(r.Body)
			var body struct {
				Content string `json:"content"`
			}
			_ = json.Unmarshal(raw, &body)
			mu.Lock()
			patchedIDs = append(patchedIDs, strings.TrimPrefix(r.URL.Path, "/open-apis/im/v1/messages/"))
			patchedBodies = append(patchedBodies, body.Content)
			mu.Unlock()
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success", "data": map[string]any{}})
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	ip := newExpiryTestPlatform(t, srv)
	rc := replyContext{chatID: "oc_chat", sessionKey: "feishu:chat:root"}
	token := mintAskq(ip, rc.sessionKey, rc.chatID, 0)
	ip.askq.bindMessage(token, "om_card_1")

	const notice = "该提问卡因超过 30 分钟未作答已失效——直接发文字即可继续"
	if err := ip.ExpireAskQuestionCard(context.Background(), rc, notice); err != nil {
		t.Fatalf("ExpireAskQuestionCard: %v", err)
	}

	mu.Lock()
	ids, bodies := append([]string(nil), patchedIDs...), append([]string(nil), patchedBodies...)
	mu.Unlock()
	if len(ids) != 1 || ids[0] != "om_card_1" {
		t.Fatalf("patched messages = %v, want [om_card_1]", ids)
	}
	for _, tag := range []string{`"button"`, `"form"`, `"input"`} {
		if strings.Contains(bodies[0], tag) {
			t.Fatalf("expired card still contains interactive %s: %s", tag, bodies[0])
		}
	}
	if !strings.Contains(bodies[0], notice) {
		t.Fatalf("expired card body missing notice: %s", bodies[0])
	}
	if _, ok := ip.askq.claim(token); ok {
		t.Fatal("card token still claimable after expiry")
	}
	claim, _ := ip.askq.peek(token)
	if claim == nil || !claim.consumed || claim.expiredNotice != notice {
		t.Fatalf("claim after expiry = %+v, want consumed with the timeout notice", claim)
	}

	// Idempotent: the second expiry must not patch again.
	if err := ip.ExpireAskQuestionCard(context.Background(), rc, notice); err != nil {
		t.Fatalf("second ExpireAskQuestionCard: %v", err)
	}
	mu.Lock()
	patchCount := len(patchedIDs)
	mu.Unlock()
	if patchCount != 1 {
		t.Fatalf("patch calls after second expiry = %d, want 1", patchCount)
	}
}
