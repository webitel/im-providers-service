package instagram

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	backoff "github.com/cenkalti/backoff/v3"

	sharedmodel "github.com/webitel/im-providers-service/internal/core/model"
	igmodel "github.com/webitel/im-providers-service/internal/instagram/model"
)

const (
	okIGSendBody       = `{"recipient_id":"igsid-1","message_id":"m_sent"}`
	igInvalidParamBody = `{"error":{"message":"(#100) Invalid parameter","type":"IGApiException","code":100}}`
	igOutsideWindow    = `{"error":{"message":"(#10) This message is sent outside of allowed window.","code":10,"error_subcode":2534022}}`
)

type igResponse struct {
	status int
	body   string
}

type igSendRecorder struct {
	mu        sync.Mutex
	responses []igResponse
	bodies    []map[string]any
}

func (r *igSendRecorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	raw, _ := io.ReadAll(req.Body)

	var body map[string]any

	_ = json.Unmarshal(raw, &body)

	r.mu.Lock()
	defer r.mu.Unlock()

	r.bodies = append(r.bodies, body)

	resp := igResponse{status: http.StatusOK, body: okIGSendBody}
	if len(r.responses) > 0 {
		resp, r.responses = r.responses[0], r.responses[1:]
	}

	w.WriteHeader(resp.status)
	_, _ = w.Write([]byte(resp.body))
}

func newIGRecordingClient(t *testing.T, responses ...igResponse) (*apiClient, *igSendRecorder) {
	t.Helper()

	rec := &igSendRecorder{responses: responses}
	srv := httptest.NewServer(rec)
	t.Cleanup(srv.Close)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	return &apiClient{client: srv.Client(), logger: logger, apiURL: srv.URL}, rec
}

func assertIGReplyMIDs(t *testing.T, rec *igSendRecorder, want []string) {
	t.Helper()

	rec.mu.Lock()
	defer rec.mu.Unlock()

	if len(rec.bodies) != len(want) {
		t.Fatalf("requests = %d, want %d", len(rec.bodies), len(want))
	}

	for i, w := range want {
		replyTo, has := rec.bodies[i]["reply_to"].(map[string]any)
		if w == "" && has {
			t.Errorf("request %d: unexpected reply_to %v", i, replyTo)
		}

		if w != "" && (!has || replyTo["mid"] != w) {
			t.Errorf("request %d: reply_to = %v, want mid %q", i, rec.bodies[i]["reply_to"], w)
		}
	}
}

func TestIGClient_ReplyTo(t *testing.T) {
	type sendFunc func(c *apiClient, replyTo string) (*sharedmodel.MessageResponse, error)

	sends := map[string]sendFunc{
		"text": func(c *apiClient, replyTo string) (*sharedmodel.MessageResponse, error) {
			return c.SendText(context.Background(), "test-token-ig", "igsid-1", "hello", replyTo)
		},
		"human agent text": func(c *apiClient, replyTo string) (*sharedmodel.MessageResponse, error) {
			return c.SendHumanAgentText(context.Background(), "test-token-ig", "igsid-1", "hello", replyTo)
		},
		"image": func(c *apiClient, replyTo string) (*sharedmodel.MessageResponse, error) {
			return c.SendMedia(context.Background(), "test-token-ig", "igsid-1", MediaImage, "https://example.com/a.png", replyTo)
		},
	}

	tests := []struct {
		name      string
		replyTo   string
		responses []igResponse
		wantErr   bool
		wantMIDs  []string
	}{
		{name: "plain message has no reply_to", wantMIDs: []string{""}},
		{name: "reply carries reply_to.mid", replyTo: "m_original", wantMIDs: []string{"m_original"}},
		{
			name:      "rejected reply target is resent once without reply_to",
			replyTo:   "m_gone",
			responses: []igResponse{{http.StatusBadRequest, igInvalidParamBody}},
			wantMIDs:  []string{"m_gone", ""},
		},
		{
			name:      "fallback failure is returned",
			replyTo:   "m_gone",
			responses: []igResponse{{http.StatusBadRequest, igInvalidParamBody}, {http.StatusBadRequest, igInvalidParamBody}},
			wantErr:   true,
			wantMIDs:  []string{"m_gone", ""},
		},
		{
			name:      "server error with invalid parameter is not resent without reply_to",
			replyTo:   "m_original",
			responses: []igResponse{{http.StatusInternalServerError, igInvalidParamBody}},
			wantErr:   true,
			wantMIDs:  []string{"m_original"},
		},
		{
			name:      "plain message with invalid parameter is not retried",
			responses: []igResponse{{http.StatusBadRequest, igInvalidParamBody}},
			wantErr:   true,
			wantMIDs:  []string{""},
		},
		{
			name:      "other error is not retried",
			replyTo:   "m_original",
			responses: []igResponse{{http.StatusBadRequest, igOutsideWindow}},
			wantErr:   true,
			wantMIDs:  []string{"m_original"},
		},
	}

	for sendName, send := range sends {
		for _, tt := range tests {
			t.Run(sendName+"/"+tt.name, func(t *testing.T) {
				c, rec := newIGRecordingClient(t, tt.responses...)

				resp, err := send(c, tt.replyTo)
				if (err != nil) != tt.wantErr {
					t.Fatalf("send error = %v, wantErr %v", err, tt.wantErr)
				}

				if !tt.wantErr && (resp == nil || resp.ID != "m_sent") {
					t.Fatalf("resp = %+v, want message id m_sent", resp)
				}

				assertIGReplyMIDs(t, rec, tt.wantMIDs)
			})
		}
	}
}

func TestIGOutbound_PassesReplyTarget(t *testing.T) {
	store := &stubGateStore{
		selectFn: func(_ context.Context, id string) (*igmodel.InstagramGate, error) {
			return &igmodel.InstagramGate{ID: id, IGToken: "test-token-ig"}, nil
		},
	}

	msg := &sharedmodel.Message{
		GateID:            "gate-1",
		To:                sharedmodel.Peer{Sub: "1234567890"},
		Text:              "hello",
		Images:            []*sharedmodel.Image{{URL: "https://example.com/a.png"}},
		ReplyToExternalID: "m_original",
	}

	t.Run("text outside the window goes out as a human agent reply", func(t *testing.T) {
		c, rec := newIGRecordingClient(t)

		if _, err := outboundProvider(c, store).SendText(context.Background(), msg); err != nil {
			t.Fatalf("SendText error = %v", err)
		}

		assertIGReplyMIDs(t, rec, []string{"m_original"})

		if rec.bodies[0]["tag"] != "HUMAN_AGENT" {
			t.Errorf("tag = %v, want HUMAN_AGENT", rec.bodies[0]["tag"])
		}
	})

	t.Run("image", func(t *testing.T) {
		c, rec := newIGRecordingClient(t)

		if _, err := outboundProvider(c, store).SendImage(context.Background(), msg); err != nil {
			t.Fatalf("SendImage error = %v", err)
		}

		assertIGReplyMIDs(t, rec, []string{"m_original"})
	})
}

func TestResilientSend_RetriesWithoutRejectedReply(t *testing.T) {
	type sendFunc func(api graphAPI) (*sharedmodel.MessageResponse, error)

	sends := map[string]sendFunc{
		"text": func(api graphAPI) (*sharedmodel.MessageResponse, error) {
			return api.SendText(context.Background(), "test-token-ig", "igsid-1", "hello", "m_gone")
		},
		"human agent text": func(api graphAPI) (*sharedmodel.MessageResponse, error) {
			return api.SendHumanAgentText(context.Background(), "test-token-ig", "igsid-1", "hello", "m_gone")
		},
		"image": func(api graphAPI) (*sharedmodel.MessageResponse, error) {
			return api.SendMedia(context.Background(), "test-token-ig", "igsid-1", MediaImage, "https://example.com/a.png", "m_gone")
		},
	}

	for name, send := range sends {
		t.Run(name, func(t *testing.T) {
			c, rec := newIGRecordingClient(t,
				igResponse{http.StatusBadRequest, igInvalidParamBody},
				igResponse{http.StatusInternalServerError, `{"error":{"message":"(#2) Service temporarily unavailable","code":2}}`},
			)

			api, _ := NewResilientGraphAPI(c, slog.New(slog.DiscardHandler)).(*ResilientGraphAPI)
			api.newBackOff = func() backoff.BackOff { return backoff.WithMaxRetries(&backoff.ZeroBackOff{}, 3) }

			if _, err := send(api); err != nil {
				t.Fatalf("send error = %v", err)
			}

			assertIGReplyMIDs(t, rec, []string{"m_gone", "", ""})
		})
	}
}
