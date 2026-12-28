package model

// ProviderCapabilities declares which delivery-status confirmations a
// channel can produce and which message operations it carries to the chat
// partner. Channels without receipts leave messages in SENT —
// an honest state, not a defect; the UI uses these flags to avoid drawing
// unreachable status marks.
type ProviderCapabilities struct {
	// SupportsDelivered is true when the provider emits delivery receipts.
	SupportsDelivered bool
	// SupportsRead is true when the provider emits read/seen receipts.
	SupportsRead bool
	// SupportsFailed is true when the provider reports failed deliveries.
	SupportsFailed bool
	// SupportsTyping is true when the provider can forward a native "typing…"
	// indicator to the external chat partner.
	SupportsTyping bool
	// SupportsReply is true when an outbound reply is shown to the chat
	// partner as a native quote of the original message.
	SupportsReply bool
	// SupportsEdit is true when the provider applies an edit of a sent message
	// on the chat partner's side.
	SupportsEdit bool
	// SupportsDelete is true when the provider removes a sent message on the
	// chat partner's side.
	SupportsDelete bool
}
