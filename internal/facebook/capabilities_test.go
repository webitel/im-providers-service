package facebook

import "testing"

func TestCapabilities_MessageOperations(t *testing.T) {
	caps := (&facebookProvider{}).Capabilities()

	if caps.SupportsReply != true {
		t.Errorf("SupportsReply = %t, want true", caps.SupportsReply)
	}

	if caps.SupportsEdit || caps.SupportsDelete {
		t.Errorf("edit/delete advertised, but the adapter does not send them: %+v", caps)
	}
}
