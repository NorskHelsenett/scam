package collector

import "testing"

func TestInt32Ptr(t *testing.T) {
	obj := map[string]any{"weight": int64(0), "port": int64(8080), "name": "x"}

	if p := Int32Ptr(obj, "weight"); p == nil || *p != 0 {
		t.Errorf("explicit weight 0: got %v, want pointer to 0", p)
	}
	if p := Int32Ptr(obj, "port"); p == nil || *p != 8080 {
		t.Errorf("port: got %v, want pointer to 8080", p)
	}
	if p := Int32Ptr(obj, "missing"); p != nil {
		t.Errorf("missing field: got %v, want nil", *p)
	}
	if p := Int32Ptr(obj, "name"); p != nil {
		t.Errorf("non-integer field: got %v, want nil", *p)
	}
	if got := Int32(obj, "missing"); got != 0 {
		t.Errorf("Int32 missing field = %d, want 0", got)
	}
}
