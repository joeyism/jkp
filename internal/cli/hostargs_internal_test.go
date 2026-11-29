package cli

import (
	"reflect"
	"testing"
)

func TestNormalizeHostArgsAcceptsPublicPositionBeforeOrAfterFlags(t *testing.T) {
	for _, tc := range []struct {
		input, want []string
		public      bool
	}{
		{[]string{"public"}, []string{}, true},
		{[]string{"public", "--port", "443"}, []string{"--port", "443"}, true},
		{[]string{"--port", "443", "public"}, []string{"--port", "443"}, true},
		{[]string{"--public", "--port", "443"}, []string{"--public", "--port", "443"}, false},
	} {
		got, public := normalizeHostArgs(tc.input)
		if public != tc.public || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("normalize(%v)=(%v,%v) want (%v,%v)", tc.input, got, public, tc.want, tc.public)
		}
	}
}
