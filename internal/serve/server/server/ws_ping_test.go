package server

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestServeWSPingEchoesID(t *testing.T) {
	f := newServeWSScopeFixture(t, true, map[string][]string{"read": {"read"}})
	conn := f.dial(t, "read")
	reply, _ := exchange(t, conn, WSMessage{ID: "deliver-1", Type: CmdPing})
	require.Equal(t, EventResponse, reply.Type)
	require.Equal(t, "deliver-1", reply.ID)
	require.Empty(t, reply.Error)
}
