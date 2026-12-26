package agenthook

import (
	"testing"

	"github.com/UberMorgott/agent-link/internal/testenv"
)

func TestMain(m *testing.M) {
	exit := testenv.Isolate()
	exit(m.Run())
}
