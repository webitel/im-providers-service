package facebook

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	backoff "github.com/cenkalti/backoff/v3"

	sharedmodel "github.com/webitel/im-providers-service/internal/core/model"
	fbmodel "github.com/webitel/im-providers-service/internal/facebook/model"
	"github.com/webitel/im-providers-service/internal/provider/graphapi"
)

const (
	okSendBody          = `{"recipient_id":"psid-1","message_id":"m_sent"}`
	invalidParamBody    = `{"error":{"message":"(#100) Invalid parameter","type":"OAuthException","code":100}}`
	noMatchingUserBody  = `{"error":{"message":"(#100) No matching user found","code":100,"error_subcode":2018001}}`
	attachmentSizeBody  = `{"error":{"message":"(#100) Attachment size exceeds allowable limit","code":100}}`
	permissionErrorBody = `{"error":{"message":"(#200) Permissions error","code":200}}`
)

type graphResponse struct {
	status int
	body   string
}

type sendRecorder struct {
	mu        sync.Mutex
	responses []graphResponse
	bodies    []map[string]any
}

func (r *sendRecorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	raw, _ := io.ReadAll(req.Body)

	var body map[string]any

	_ = json.Unmarshal(raw, &body)

	r.mu.Lock()
	defer r.mu.Unlock()

	r.bodies = append(r.bodies, body)

	resp := graphResponse{status: http.StatusOK, body: okSendBody}
	if len(r.responses) > 0 {
		resp, r.responses = r.responses[0], r.responses[1:]
	}

	w.WriteHeader(resp.status)
	_, _ = w.Write([]byte(resp.body))
}

func newRecordingClient(t *testing.T, responses ...graphResponse) (*apiClient, *sendRecorder) {
	t.Helper()

	rec := &sendRecorder{responses: responses}
	srv := httptest.NewServer(rec)
	t.Cleanup(srv.Close)

	return &apiClient{client: srv.Client(), logger: discardLogger(), apiURL: srv.URL}, rec
}

func replyMID(body map[string]any) (string, bool) {
	replyTo, ok := body["reply_to"].(map[string]any)
	if !ok {
		return "", false
	}

	mid, _ := replyTo["mid"].(string)

	return mid, true
}

func TestSendText_ReplyTo(t *testing.T) {
	tests := []struct {
		name      string
		replyTo   string
		responses []graphResponse
		wantErr   bool
		wantMIDs  []string // reply_to.mid per request, "" = no reply_to
	}{
		{
			name:     "plain message has no reply_to",
			wantMIDs: []string{""},
		},
		{
			name:     "reply carries reply_to.mid",
			replyTo:  "m_original",
			wantMIDs: []string{"m_original"},
		},
		{
			name:      "rejected reply target is resent once without reply_to",
			replyTo:   "m_gone",
			responses: []graphResponse{{http.StatusBadRequest, invalidParamBody}},
			wantMIDs:  []string{"m_gone", ""},
		},
		{
			name:      "fallback failure is returned",
			replyTo:   "m_gone",
			responses: []graphResponse{{http.StatusBadRequest, invalidParamBody}, {http.StatusBadRequest, invalidParamBody}},
			wantErr:   true,
			wantMIDs:  []string{"m_gone", ""},
		},
		{
			name:      "server error with invalid parameter is not resent without reply_to",
			replyTo:   "m_original",
			responses: []graphResponse{{http.StatusInternalServerError, invalidParamBody}},
			wantErr:   true,
			wantMIDs:  []string{"m_original"},
		},
		{
			name:      "recipient error is not retried",
			replyTo:   "m_original",
			responses: []graphResponse{{http.StatusBadRequest, noMatchingUserBody}},
			wantErr:   true,
			wantMIDs:  []string{"m_original"},
		},
		{
			name:      "other client error is not retried",
			replyTo:   "m_original",
			responses: []graphResponse{{http.StatusForbidden, permissionErrorBody}},
			wantErr:   true,
			wantMIDs:  []string{"m_original"},
		},
		{
			name:      "plain message with invalid parameter is not retried",
			responses: []graphResponse{{http.StatusBadRequest, invalidParamBody}},
			wantErr:   true,
			wantMIDs:  []string{""},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, rec := newRecordingClient(t, tt.responses...)

			resp, err := c.SendText(context.Background(), "test-token-page", "psid-1", "hello", tt.replyTo)
			if (err != nil) != tt.wantErr {
				t.Fatalf("SendText() error = %v, wantErr %v", err, tt.wantErr)
			}

			if !tt.wantErr && (resp == nil || resp.ID != "m_sent") {
				t.Fatalf("SendText() resp = %+v, want message id m_sent", resp)
			}

			assertReplyMIDs(t, rec, tt.wantMIDs)
		})
	}
}

func TestSendMedia_ReplyTo(t *testing.T) {
	t.Run("reply carries reply_to.mid next to the attachment", func(t *testing.T) {
		c, rec := newRecordingClient(t)

		if _, err := c.SendMedia(context.Background(), "test-token-page", "psid-1", MediaImage, "https://example.com/a.png", "m_original"); err != nil {
			t.Fatalf("SendMedia() error = %v", err)
		}

		assertReplyMIDs(t, rec, []string{"m_original"})

		msg, _ := rec.bodies[0]["message"].(map[string]any)
		if _, ok := msg["attachment"]; !ok {
			t.Fatalf("message.attachment missing: %v", rec.bodies[0])
		}
	})

	t.Run("attachment error is not retried without reply_to", func(t *testing.T) {
		c, rec := newRecordingClient(t, graphResponse{http.StatusBadRequest, attachmentSizeBody})

		if _, err := c.SendMedia(context.Background(), "test-token-page", "psid-1", MediaFile, "https://example.com/a.pdf", "m_original"); err == nil {
			t.Fatal("SendMedia() expected an error")
		}

		assertReplyMIDs(t, rec, []string{"m_original"})
	})
}

func assertReplyMIDs(t *testing.T, rec *sendRecorder, want []string) {
	t.Helper()

	rec.mu.Lock()
	defer rec.mu.Unlock()

	if len(rec.bodies) != len(want) {
		t.Fatalf("requests = %d, want %d", len(rec.bodies), len(want))
	}

	for i, w := range want {
		mid, has := replyMID(rec.bodies[i])
		if w == "" && has {
			t.Errorf("request %d: unexpected reply_to %v", i, rec.bodies[i]["reply_to"])
		}

		if w != "" && mid != w {
			t.Errorf("request %d: reply_to.mid = %q, want %q", i, mid, w)
		}
	}
}

type stubFacebookStore struct{}

func (stubFacebookStore) Insert(context.Context, int64, *fbmodel.FacebookGate) error { return nil }

func (stubFacebookStore) Select(_ context.Context, id string) (*fbmodel.FacebookGate, error) {
	return &fbmodel.FacebookGate{ID: id, PageToken: "test-token-page"}, nil
}

func (stubFacebookStore) SelectByPageAndURI(context.Context, string, string) (*fbmodel.FacebookGate, error) {
	return nil, nil //nolint:nilnil
}

func (stubFacebookStore) Update(context.Context, *fbmodel.FacebookGate) error { return nil }

func (stubFacebookStore) Unbind(context.Context, string) error { return nil }

func TestOutbound_PassesReplyTarget(t *testing.T) {
	msg := &sharedmodel.Message{
		GateID:            "gate-1",
		To:                sharedmodel.Peer{Sub: "1234567890"},
		Text:              "hello",
		Images:            []*sharedmodel.Image{{URL: "https://example.com/a.png"}},
		Documents:         []*sharedmodel.Document{{URL: "https://example.com/a.pdf"}},
		ReplyToExternalID: "m_original",
	}

	type sendFunc func(ctx context.Context, req *sharedmodel.Message) (*sharedmodel.MessageResponse, error)

	sends := map[string]func(p *facebookProvider) sendFunc{
		"text":     func(p *facebookProvider) sendFunc { return p.SendText },
		"image":    func(p *facebookProvider) sendFunc { return p.SendImage },
		"document": func(p *facebookProvider) sendFunc { return p.SendDocument },
	}

	for name, send := range sends {
		t.Run(name, func(t *testing.T) {
			c, rec := newRecordingClient(t)
			p := &facebookProvider{api: c, repo: stubFacebookStore{}, logger: discardLogger()}

			if _, err := send(p)(context.Background(), msg); err != nil {
				t.Fatalf("send error = %v", err)
			}

			assertReplyMIDs(t, rec, []string{"m_original"})
		})
	}
}

func TestResilientSend_RetriesWithoutRejectedReply(t *testing.T) {
	type sendFunc func(api graphAPI) (*sharedmodel.MessageResponse, error)

	sends := map[string]sendFunc{
		"text": func(api graphAPI) (*sharedmodel.MessageResponse, error) {
			return api.SendText(context.Background(), "test-token-page", "psid-1", "hello", "m_gone")
		},
		"media": func(api graphAPI) (*sharedmodel.MessageResponse, error) {
			return api.SendMedia(context.Background(), "test-token-page", "psid-1", MediaImage, "https://example.com/a.png", "m_gone")
		},
	}

	for name, send := range sends {
		t.Run(name, func(t *testing.T) {
			c, rec := newRecordingClient(t,
				graphResponse{http.StatusBadRequest, invalidParamBody},
				graphResponse{http.StatusInternalServerError, `{"error":{"message":"(#2) Service temporarily unavailable","code":2}}`},
			)

			api, _ := newResilientGraphAPI(c, discardLogger()).(*resilientGraphAPI)
			api.newBackOff = func() backoff.BackOff { return backoff.WithMaxRetries(&backoff.ZeroBackOff{}, 3) }

			if _, err := send(api); err != nil {
				t.Fatalf("send error = %v", err)
			}

			assertReplyMIDs(t, rec, []string{"m_gone", "", ""})
		})
	}
}

func TestSendText_FallbackErrorKeepsGraphError(t *testing.T) {
	c, _ := newRecordingClient(t,
		graphResponse{http.StatusBadRequest, invalidParamBody},
		graphResponse{http.StatusForbidden, permissionErrorBody},
	)

	_, err := c.SendText(context.Background(), "test-token-page", "psid-1", "hello", "m_gone")

	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden {
		t.Fatalf("error = %v, want the fallback's *APIError with status 403", err)
	}

	if !graphapi.IsReplyDropped(err) {
		t.Fatalf("error = %v, want it marked as sent without reply_to", err)
	}

	if want := "fb send: " + apiErr.Error(); err.Error() != want {
		t.Errorf("error text = %q, want the fallback's own %q", err.Error(), want)
	}
}
