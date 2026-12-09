package server

import (
	"reflect"
	"testing"

	"github.com/tributary-ai/llm-router-waf/internal/types"
)

func TestCalledToolNames(t *testing.T) {
	resp := &types.ChatResponse{Choices: []types.Choice{{Message: types.Message{ToolCalls: []types.ToolCall{
		{ID: "a", Function: types.Function{Name: "Edit"}}, {ID: "b"}, {ID: "c", Function: types.Function{Name: "Read"}},
	}}}}}
	if got := calledToolNames(resp); !reflect.DeepEqual(got, []string{"Edit", "Read"}) {
		t.Fatalf("got %v", got)
	}
	if calledToolNames(nil) != nil {
		t.Fatal("nil response")
	}
}

// Streamed calls are assembled from deltas: the name may arrive on a later
// fragment than the id.
func TestStreamToolCallNames(t *testing.T) {
	var st streamToolCalls
	st.add(types.ToolCall{ID: "t1"})
	st.add(types.ToolCall{Function: types.Function{Name: "Bash"}})
	st.add(types.ToolCall{ID: "t2", Function: types.Function{Name: "Edit"}})
	st.add(types.ToolCall{Function: types.Function{Arguments: "{}"}})
	st.add(types.ToolCall{ID: "t3"})
	if got := st.names(); !reflect.DeepEqual(got, []string{"Bash", "Edit"}) {
		t.Fatalf("got %v", got)
	}
}
