package viberbm

import "testing"

func TestCapabilities_MessageOperations(t *testing.T) {
	caps := (&viberBMProvider{}).Capabilities()

	if caps.SupportsReply != false {
		t.Errorf("SupportsReply = %t, want false", caps.SupportsReply)
	}

	if caps.SupportsEdit || caps.SupportsDelete {
		t.Errorf("edit/delete advertised, but the adapter does not send them: %+v", caps)
	}
}
