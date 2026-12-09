package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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

func TestControllerCommand(t *testing.T) {
	var got []ControllerConfig
	a := defaultActions()
	a.controller = func(_ context.Context, c ControllerConfig) error { got = append(got, c); return nil }
	for _, args := range [][]string{
		{"controller"},
		{"controller", "--config", "/tmp/c.yaml", "--admin-socket", "/tmp/c/c.sock", "--log-format", "json"},
	} {
		cmd := newCommand(a)
		cmd.SetArgs(args)
		require.NoError(t, cmd.Execute())
	}
	require.Len(t, got, 2)
	assert.Equal(t, "/etc/fc-scaleset/controller.yaml", got[0].ConfigFile)
	assert.Equal(t, controller.DefaultAdminSocket, got[0].AdminSocket)
	assert.Equal(t, "/tmp/c.yaml", got[1].ConfigFile)
	assert.Equal(t, "/tmp/c/c.sock", got[1].AdminSocket)
	assert.Equal(t, "json", got[1].LogFormat)
}

func TestCtlCommands(t *testing.T) {
	var tokens, servers []CtlConfig
	a := defaultActions()
	a.ctlJoinToken = func(_ context.Context, c CtlConfig) error { tokens = append(tokens, c); return nil }
	a.ctlServers = func(_ context.Context, c CtlConfig) error { servers = append(servers, c); return nil }
	for _, args := range [][]string{
		{"ctl", "join-token", "create"},
		{"ctl", "--admin-socket", "/tmp/c.sock", "join-token", "create", "--labels", "zone=fsn1,pool=big", "--dedicated", "pool", "--uses", "3", "--ttl", "7d", "--json"},
		{"ctl", "servers"},
		{"ctl", "servers", "--json", "--admin-socket", "/tmp/c.sock"},
	} {
		cmd := newCommand(a)
		cmd.SetArgs(args)
		require.NoError(t, cmd.Execute(), args)
	}
	require.Len(t, tokens, 2)
	assert.Equal(t, CtlConfig{AdminSocket: controller.DefaultAdminSocket, Uses: 1, TTL: "1h"}, tokens[0])
	assert.Equal(t, CtlConfig{AdminSocket: "/tmp/c.sock", Labels: []string{"zone=fsn1", "pool=big"}, Dedicated: []string{"pool"}, Uses: 3, TTL: "7d", JSON: true}, tokens[1])
	require.Len(t, servers, 2)
	assert.Equal(t, CtlConfig{AdminSocket: controller.DefaultAdminSocket, Uses: 1, TTL: "1h"}, servers[0])
	assert.Equal(t, "/tmp/c.sock", servers[1].AdminSocket)
	assert.True(t, servers[1].JSON)

	// Labels are key=value, checked before the controller is asked.
	err := ctlJoinToken(context.Background(), CtlConfig{AdminSocket: "/nonexistent/c.sock", Labels: []string{"zone"}, Uses: 1, TTL: "1h"})
	require.ErrorContains(t, err, `label "zone" isn't key=value`)
}
