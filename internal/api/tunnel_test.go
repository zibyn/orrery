package api

import (
	"testing"

	"github.com/google/uuid"
)

// An Agent below the minor that names the Sandbox in the PTY path still gets
// the path it serves (the operations model: the Control Plane upgrades first).
func TestPTYAgentPathFollowsAgentMinor(t *testing.T) {
	sandbox, exec := uuid.New(), uuid.NewString()
	old, current := "/execs/"+exec+"/pty", "/sandboxes/"+sandbox.String()+"/execs/"+exec+"/pty"
	six, seven := int32(6), int32(7)
	for _, tt := range []struct {
		minor *int32
		want  string
	}{{nil, old}, {&six, old}, {&seven, current}} {
		if got := ptyAgentPath(tt.minor, sandbox, exec); got != tt.want {
			t.Errorf("minor %v: path = %s, want %s", tt.minor, got, tt.want)
		}
	}
}
