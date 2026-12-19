package api

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"capivaraflow/internal/auth"
	"capivaraflow/internal/domain"
)

// capi room and the MCP room tools go through the same API.
func TestRoomsCLIAndMCP(t *testing.T) {
	f := ctlServer(t)
	ctx := context.Background()
	var calls atomic.Int32
	f.api.Rooms.Providers = echoProviders{echo{&calls}}
	prov := &domain.LLMProvider{WorkspaceID: f.ws, Kind: "openai_compat", Name: "Local", BaseURL: "http://127.0.0.1:9/v1"}
	if err := f.st.CreateProvider(ctx, prov); err != nil {
		t.Fatal(err)
	}
	has(t, ctlOK(t, "rooms", "create", "Product", "--agent", "Astrinha=Local", "--agent", "Claudinho=Local:qwen3"), "Created room Product")
	has(t, ctlOK(t, "rooms"), "Product", "Astrinha, Claudinho")
	has(t, ctlOK(t, "rooms", "show", "Product"), "@Astrinha", "@Claudinho", "qwen3")
	ctlFails(t, "--accept-providers", "rooms", "say", "Product", "hello")
	out := ctlOK(t, "rooms", "say", "Product", "hello", "--accept-providers")
	has(t, out, "@Astrinha", "@Claudinho (qwen3)", "noted")
	has(t, ctlOK(t, "rooms", "log", "Product"), "Admin", "hello", "@Claudinho")

	token, hash, err := auth.NewToken("lf_")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.CreateAPIKey(ctx, f.admin.ID, "agent", token[:10], hash, []string{"mcp"}, false); err != nil {
		t.Fatal(err)
	}
	mcp := func(tool string, args map[string]any) string {
		t.Helper()
		r := httptest.NewRequest("POST", "/mcp", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		out, err := f.api.mcpTool(r, tool, args)
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		return out
	}
	has(t, mcp("list_rooms", map[string]any{}), "Product")
	posted := mcp("post_room_message", map[string]any{"room": "Product", "text": "@Astrinha one more"})
	if !strings.Contains(posted, `"Astrinha"`) || strings.Contains(posted, `"Claudinho"`) {
		t.Fatalf("called: %s", posted)
	}
	rooms, _ := f.st.ListRooms(ctx, f.ws, "")
	waitRoom(t, tenants{ctlFixture: f}, rooms[0].ID)
	has(t, mcp("read_room", map[string]any{"room": "Product"}), "one more", "Astrinha", "noted")
}
