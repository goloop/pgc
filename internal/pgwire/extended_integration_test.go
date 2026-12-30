//go:build integration

package pgwire

import (
	"errors"
	"io"
	"testing"
)

func TestIntegrationBindAndSync(t *testing.T) {
	c, _ := dialIntegration(t)
	for _, in := range []string{"bad", "41"} {
		st, err := c.Describe("SELECT $1::int + 1 AS answer, $2::text AS empty, $3::text AS missing")
		if err != nil {
			t.Fatal(err)
		}
		s, err := c.Bind(t.Context(), st, [][]byte{[]byte(in), {}, nil})
		if in == "bad" {
			var e *ServerError
			if !errors.As(err, &e) || e.Code != "22P02" || !c.Ready() || errors.Is(err, ErrOutcomeUnknown) {
				t.Fatal(err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.Next()
		if err != nil || string(got[0]) != "42" || got[1] == nil || got[2] != nil {
			t.Fatal(got, err)
		}
		if _, err := s.Next(); err != io.EOF || !c.Ready() {
			t.Fatal(err)
		}
	}
	st, err := c.Describe("SET application_name='wire test'")
	if err != nil {
		t.Fatal(err)
	}
	s, err := c.Bind(t.Context(), st, nil)
	if err != nil || s.Tag() != "SET" || c.Parameter("application_name") != "wire test" {
		t.Fatal(err, c.params)
	}
}
