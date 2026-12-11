package middleware

import (
	"net/http/httptest"
	"testing"
)

func TestKitchenIdIsReadAsTheKitchen(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers map[string]string
		query   string
		want    string
	}{
		{"X-Kitchen", map[string]string{"X-Kitchen": "a"}, "", "a"},
		{"X-Kitchen-Id alone", map[string]string{"X-Kitchen-Id": "b"}, "", "b"},
		{"X-Kitchen wins", map[string]string{"X-Kitchen": "a", "X-Kitchen-Id": "b"}, "", "a"},
		{"query", nil, "c", "c"},
		{"none", nil, "", "default"},
	} {
		r := httptest.NewRequest("GET", "/x?kitchen="+tc.query, nil)
		for k, v := range tc.headers {
			r.Header.Set(k, v)
		}
		if got := KitchenFromRequest(r); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
}
