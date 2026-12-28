package instagram

import "testing"

func TestCapabilities_MessageOperations(t *testing.T) {
	caps := (&instagramProvider{}).Capabilities()

	if caps.SupportsReply != true {
		t.Errorf("SupportsReply = %t, want true", caps.SupportsReply)
	}

	if caps.SupportsEdit || caps.SupportsDelete {
		t.Errorf("edit/delete advertised, but the adapter does not send them: %+v", caps)
	}
}
