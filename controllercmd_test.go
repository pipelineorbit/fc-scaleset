package main

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/controller"
)

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestAJoinTokenThatCantBeShownFails(t *testing.T) {
	tok := controller.JoinTokenResponse{ID: "abc", Token: "fcs1.abc.not-a-real-secret.ca", ExpiresAt: time.Unix(0, 0)}
	for _, asJSON := range []bool{false, true} {
		err := printJoinToken(brokenWriter{}, io.Discard, tok, asJSON)
		if err == nil || !strings.Contains(err.Error(), "join token abc was made but couldn't be shown") {
			t.Fatalf("json=%v: got %v", asJSON, err)
		}
		if strings.Contains(err.Error(), tok.Token) {
			t.Fatal("the error holds the token")
		}
	}
	var out bytes.Buffer
	if err := printJoinToken(&out, io.Discard, tok, false); err != nil || out.String() != tok.Token+"\n" {
		t.Fatalf("%q %v", out.String(), err)
	}
}
