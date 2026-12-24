package main

import (
	"reflect"
	"testing"
)

func TestSplitDiagArgs(t *testing.T) {
	cases := []struct {
		in        []string
		wantFlags []string
		wantPos   []string
	}{
		{[]string{"1.1.1.1", "--port", "443", "--json"}, []string{"--port", "443", "--json"}, []string{"1.1.1.1"}},
		{[]string{"--port=8443", "example.com"}, []string{"--port=8443"}, []string{"example.com"}},
		{[]string{"--hosts", "a,b", "--ports", "22,80"}, []string{"--hosts", "a,b", "--ports", "22,80"}, nil},
	}
	for _, tc := range cases {
		f, p := splitDiagArgs(tc.in)
		if !reflect.DeepEqual(f, tc.wantFlags) || !reflect.DeepEqual(p, tc.wantPos) {
			t.Fatalf("splitDiagArgs(%v) = (%v, %v), want (%v, %v)", tc.in, f, p, tc.wantFlags, tc.wantPos)
		}
	}
}
