package bot

import (
	"context"
	"log/slog"
	"testing"

	coremodel "github.com/webitel/im-providers-service/internal/core/model"
)

func TestGetReplyTo(t *testing.T) {
	p := &Provider{log: slog.New(slog.DiscardHandler)}
	ctx := context.Background()

	t.Run("no reply target", func(t *testing.T) {
		if got := p.getReplyTo(ctx, &coremodel.Message{}); got != nil {
			t.Fatalf("getReplyTo() = %+v, want nil", got)
		}
	})

	t.Run("reply target is quoted and may be missing", func(t *testing.T) {
		got := p.getReplyTo(ctx, &coremodel.Message{ReplyToExternalID: "42"})
		if got == nil || got.MessageID == nil || *got.MessageID != 42 {
			t.Fatalf("MessageID = %+v, want 42", got)
		}

		if got.AllowSendingWithoutReply == nil || !*got.AllowSendingWithoutReply {
			t.Fatal("AllowSendingWithoutReply must be true so a deleted target does not block the reply")
		}
	})

	t.Run("non-numeric reply target is sent without a quote", func(t *testing.T) {
		if got := p.getReplyTo(ctx, &coremodel.Message{ReplyToExternalID: "abc"}); got != nil {
			t.Fatalf("getReplyTo() = %+v, want nil", got)
		}
	})
}
