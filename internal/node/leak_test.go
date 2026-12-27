package node

import (
	"os"
	"strings"
	"testing"

	"github.com/UberMorgott/agent-link/internal/testenv"
	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv(fakeAgyEnv); mode != "" {
		os.Exit(fakeAgy(mode, os.Args[1:]))
	}
	if mode := os.Getenv(fakeTurnEnv); mode != "" {
		os.Exit(fakeTurn(mode, os.Args[1:]))
	}
	clearAgentEnv()
	goleak.VerifyTestMain(m, goleak.Cleanup(testenv.Isolate()))
}

// clearAgentEnv keeps the tests hermetic: the agent session that runs go test
// (Claude Code, Codex, an AgentLink seat) must not steer them.
// A test's own helper process (AGENTLINK_TEST_*, AGENTLINK_FAKE_*) keeps the
// environment its test gave it.
func clearAgentEnv() {
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "AGENTLINK_TEST_") || strings.HasPrefix(kv, "AGENTLINK_FAKE_") {
			return
		}
	}
	for _, k := range []string{"AGENTLINK_API", "AGENTLINK_PROJECT_ID", "AGENTLINK_CHAT_ID", "AGENTLINK_JOB_ID", "AGENTLINK_SEAT",
		"CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID", "CODEX_SESSION_ID", "CLAUDE_CODE_MESSAGING_SOCKET", "CLAUDE_CODE_MESSAGING_TOKEN"} {
		_ = os.Unsetenv(k)
	}
}
