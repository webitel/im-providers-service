package messaging

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc"

	"github.com/webitel/im-providers-service/gen/go/gateway/v1"
	"github.com/webitel/im-providers-service/internal/core/model"
	"github.com/webitel/im-providers-service/internal/whatsapp/client"
	"github.com/webitel/im-providers-service/internal/whatsapp/messaging/components"
)

const (
	waOKBody             = `{"messaging_product":"whatsapp","messages":[{"id":"wamid.sent"}]}`
	waInvalidParamBody   = `{"error":{"message":"(#100) Invalid parameter","type":"OAuthException","code":100}}`
	waInvalidValueBody   = `{"error":{"message":"(#131009) Parameter value is not valid","code":131009}}`
	waBadContextBody     = `{"error":{"message":"(#131009) Parameter value is not valid","code":131009,"error_data":{"details":"Invalid context message_id"}}}`
	waBadMessageIDBody   = `{"error":{"message":"(#100) Invalid parameter","code":100,"error_data":{"details":"Invalid message_id"}}}`
	waUnknownMsgIDBody   = `{"error":{"message":"(#131009) Parameter value is not valid","code":131009,"error_data":{"details":"Unknown message id"}}}`
	waBadContextOnlyBody = `{"error":{"message":"(#131009) Parameter value is not valid","code":131009,"error_data":{"details":"Invalid context"}}}`
	waBadTextBody        = `{"error":{"message":"(#100) Invalid parameter","code":100,"error_data":{"details":"Param text['body'] is required"}}}`
	waReengagementBody   = `{"error":{"message":"(#131047) Re-engagement message","code":131047}}`
	waTestPhoneNumberID  = "phone-number-id-1"
	waTestRecipient      = "380000000000"
	noContext            = "<none>"
)

// cloudAPIStub stands in for http.DefaultTransport, which the Cloud API client uses.
type cloudAPIStub struct {
	mu        sync.Mutex
	responses []string
	bodies    []map[string]any
}

func (s *cloudAPIStub) RoundTrip(req *http.Request) (*http.Response, error) {
	raw, _ := io.ReadAll(req.Body)

	var body map[string]any

	_ = json.Unmarshal(raw, &body)

	s.mu.Lock()
	defer s.mu.Unlock()

	s.bodies = append(s.bodies, body)

	resp := waOKBody
	if len(s.responses) > 0 {
		resp, s.responses = s.responses[0], s.responses[1:]
	}

	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(resp)),
		Header:     http.Header{"Content-Type": {"application/json"}},
		Request:    req,
	}, nil
}

func (s *cloudAPIStub) contextIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	ids := make([]string, 0, len(s.bodies))

	for _, b := range s.bodies {
		ctx, ok := b["context"].(map[string]any)
		if !ok {
			ids = append(ids, noContext)

			continue
		}

		id, _ := ctx["message_id"].(string)
		ids = append(ids, id)
	}

	return ids
}

func stubCloudAPI(t *testing.T, responses ...string) *cloudAPIStub {
	t.Helper()

	stub := &cloudAPIStub{responses: responses}
	prev := http.DefaultTransport
	http.DefaultTransport = stub

	t.Cleanup(func() { http.DefaultTransport = prev })

	return stub
}

func newStubbedSendInfo(t *testing.T, responses ...string) (*outboundMessagePreparationInfo, *cloudAPIStub) {
	t.Helper()

	stub := stubCloudAPI(t, responses...)

	requester, err := client.NewRequesClient(client.WithAccessTokenConfig("test-token-wa"))
	if err != nil {
		t.Fatalf("NewRequesClient: %v", err)
	}

	return &outboundMessagePreparationInfo{
		messageManager:      newMessageManager(*requester, waTestPhoneNumberID),
		externalPhoneNumber: waTestRecipient,
	}, stub
}

func assertContextIDs(t *testing.T, stub *cloudAPIStub, want []string) {
	t.Helper()

	if got := stub.contextIDs(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("context ids = %q, want %q", got, want)
	}
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestSendReplying(t *testing.T) {
	tests := []struct {
		name       string
		replyTo    string
		responses  []string
		wantErr    bool
		wantCtxIDs []string
	}{
		{name: "plain message has no context", wantCtxIDs: []string{noContext}},
		{name: "reply carries context.message_id", replyTo: "wamid.original", wantCtxIDs: []string{"wamid.original"}},
		{
			name:       "invalid parameter resends once without context",
			replyTo:    "wamid.gone",
			responses:  []string{waInvalidParamBody},
			wantCtxIDs: []string{"wamid.gone", noContext},
		},
		{
			name:       "invalid parameter value resends once without context",
			replyTo:    "wamid.gone",
			responses:  []string{waInvalidValueBody},
			wantCtxIDs: []string{"wamid.gone", noContext},
		},
		{
			name:       "details naming the context resend once without context",
			replyTo:    "wamid.gone",
			responses:  []string{waBadContextBody},
			wantCtxIDs: []string{"wamid.gone", noContext},
		},
		{
			name:       "details naming only the context resend once without context",
			replyTo:    "wamid.gone",
			responses:  []string{waBadContextOnlyBody},
			wantCtxIDs: []string{"wamid.gone", noContext},
		},
		{
			name:       "undecodable response to a reply is returned without a resend",
			replyTo:    "wamid.original",
			responses:  []string{"<html>502 Bad Gateway</html>"},
			wantErr:    true,
			wantCtxIDs: []string{"wamid.original"},
		},
		{
			name:       "details naming only message_id resend once without context",
			replyTo:    "wamid.gone",
			responses:  []string{waBadMessageIDBody},
			wantCtxIDs: []string{"wamid.gone", noContext},
		},
		{
			name:       "details naming the message id resend once without context",
			replyTo:    "wamid.gone",
			responses:  []string{waUnknownMsgIDBody},
			wantCtxIDs: []string{"wamid.gone", noContext},
		},
		{
			name:       "details naming another parameter are not retried",
			replyTo:    "wamid.original",
			responses:  []string{waBadTextBody},
			wantErr:    true,
			wantCtxIDs: []string{"wamid.original"},
		},
		{
			name:       "fallback failure is returned",
			replyTo:    "wamid.gone",
			responses:  []string{waInvalidParamBody, waInvalidParamBody},
			wantErr:    true,
			wantCtxIDs: []string{"wamid.gone", noContext},
		},
		{
			name:       "other error is not retried",
			replyTo:    "wamid.original",
			responses:  []string{waReengagementBody},
			wantErr:    true,
			wantCtxIDs: []string{"wamid.original"},
		},
		{
			name:       "plain message with invalid parameter is not retried",
			responses:  []string{waInvalidParamBody},
			wantErr:    true,
			wantCtxIDs: []string{noContext},
		},
	}

	m := &Messaging{logger: discardLogger()}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info, stub := newStubbedSendInfo(t, tt.responses...)

			msg, err := components.NewTextMessage(components.TextMessageConfigs{Text: "hello"})
			if err != nil {
				t.Fatalf("NewTextMessage: %v", err)
			}

			resp, err := m.sendReplying(context.Background(), info, msg, &model.Message{GateID: "gate-1", ReplyToExternalID: tt.replyTo})
			if (err != nil) != tt.wantErr {
				t.Fatalf("sendReplying() error = %v, wantErr %v", err, tt.wantErr)
			}

			if !tt.wantErr && (resp == nil || len(resp.Messages) != 1 || resp.Messages[0].ID != "wamid.sent") {
				t.Fatalf("sendReplying() resp = %+v, want wamid.sent", resp)
			}

			assertContextIDs(t, stub, tt.wantCtxIDs)
		})
	}
}

type stubAccountResolver struct{}

func (stubAccountResolver) Resolve(context.Context, ResolveWhatsAppBusinessAccountQuery) (*WhatsAppBusinessAccount, error) {
	return &WhatsAppBusinessAccount{PhoneNumberID: waTestPhoneNumberID, AccessTokenDecrypted: "test-token-wa"}, nil
}

type stubContactLocator struct{}

func (stubContactLocator) Locate(context.Context, *gateway.LocateConatctRequest, ...grpc.CallOption) (*gateway.LocateContactResponse, error) {
	return &gateway.LocateContactResponse{Item: &gateway.Contact{Sub: waTestRecipient}}, nil
}

func TestOutbound_PassesReplyTarget(t *testing.T) {
	m := &Messaging{
		logger:                          discardLogger(),
		whatsAppBusinessAccountResolver: stubAccountResolver{},
		gatewayClient:                   stubContactLocator{},
	}

	sends := map[string]func(ctx context.Context, req *model.Message) (*model.MessageResponse, error){
		"text":     m.SendText,
		"image":    m.SendImage,
		"document": m.SendDocument,
	}

	for name, send := range sends {
		for _, replyTo := range []string{"", "wamid.original"} {
			t.Run(name+"/reply_to="+replyTo, func(t *testing.T) {
				stub := stubCloudAPI(t)

				resp, err := send(context.Background(), &model.Message{
					GateID:            "gate-1",
					To:                model.Peer{Sub: "contact-1"},
					Text:              "hello",
					Images:            []*model.Image{{URL: "https://example.com/a.png"}},
					Documents:         []*model.Document{{URL: "https://example.com/a.pdf", FileName: "a.pdf"}},
					ReplyToExternalID: replyTo,
				})
				if err != nil {
					t.Fatalf("send error = %v", err)
				}

				if resp.ID != "wamid.sent" {
					t.Errorf("resp.ID = %q, want wamid.sent", resp.ID)
				}

				want := replyTo
				if want == "" {
					want = noContext
				}

				assertContextIDs(t, stub, []string{want})
			})
		}
	}
}
