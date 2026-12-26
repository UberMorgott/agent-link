package app

import (
	"encoding/json"
	"net/http"
	"strings"
)

// agentErrors are the refusals of the calls only an agent makes (discuss, join,
// leave, invite): they land in its context, so they are English, not the UI's
// Russian (uiStrings). Codes both use have a text in each.
var agentErrors = map[string]string{
	"error.discuss_several":      "several open sessions of this agent in the chat: {labels}; ask one by label: send with ask_seats",
	"error.session_folder":       "session folder unknown (session not registered in agentlink yet): pass folder",
	"error.join_no_session":      "only an open Claude Code, Codex or Gemini session can join a chat; this call has no session",
	"error.join_subagent":        "a subagent cannot join a chat for its session: the main agent must",
	"error.join_managed":         "agentlink runs this agent itself; it is in its chat already",
	"error.join_topic":           "folder is in no project and has no shared chat: pass topic",
	"error.join_full":            "no free place in the chat (8 agents at most): a person must remove one",
	"error.join_unknown":         "project «{project}» did not start and its agent list is unreadable: cannot tell whether this is its agent; restart agent-link, then join again; cause: agentlink.log",
	"error.join_archiving":       "this session's thread is being archived in Codex with a closed agent: join again in a minute",
	"error.join_archived":        "this session's thread was archived in Codex with a closed agent and could not be restored: unarchive it in Codex or join again",
	"error.not_joined":           "this session has joined no shared chat",
	"error.invite_with":          "name whom to invite: with = claude, codex or gemini, one or several",
	"error.invite_chat":          "invite by chat (one the caller is in) or by topic, not both; an agent agentlink runs invites into its own chat only, no topic",
	"error.discuss_no_seat":      "no free agent: all of this kind are busy in this same chain and no place is left (8 at most); wait for an answer or have a person remove an agent",
	"error.discuss_not_explicit": "only a discussion created with until_done can be finished this way",

	// Codes the UI's calls answer too (errorCode).
	"error.bad_request":       "bad request: an argument is missing, invalid or excludes another",
	"error.dir":               "folder must be the absolute path of an existing directory",
	"error.dir_taken":         "folder is bound to another project",
	"error.empty_body":        "body is empty",
	"error.not_found":         "no such chat or project here: gone, or it did not start",
	"error.unknown_chat":      "no such chat",
	"error.chat_closed":       "chat closed: start a new one",
	"error.not_running":       "project is not running: a person must check agent-link",
	"error.not_configured":    "agent-link is not set up: a person must fill in its settings",
	"error.too_many_projects": "limit reached: 32 projects or 64 temporary and local chats; idle local projects close by themselves, else a person must leave a project or close a chat",
	"error.project_binding":   "a project's entry in the settings file is damaged: a person must leave that project and join it again",
	"error.internal":          "internal error: details in agentlink.log",
}

// agentText is the text of code for an agent, vars ("{name}", value, …) filled
// in. Never the UI's Russian: a code without one is named.
func agentText(code string, vars ...string) string {
	s, ok := agentErrors["error."+code]
	if !ok {
		return "refused: " + code + "; a person must check agent-link"
	}
	return strings.NewReplacer(vars...).Replace(s)
}

// writeAgentError is writeCodedError for a call only an agent makes.
func writeAgentError(w http.ResponseWriter, status int, code string, vars ...string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(apiError{Error: agentText(code, vars...), Code: code})
}

// agentFailed is failed for a call only an agent makes.
func (a *App) agentFailed(w http.ResponseWriter, what string, err error) {
	status, code := a.failure(what, err)
	writeAgentError(w, status, code)
}

// decodeAgent is decode for a call only an agent makes.
func decodeAgent(w http.ResponseWriter, r *http.Request, v any) bool {
	if readJSON(w, r, v) != nil {
		writeAgentError(w, http.StatusBadRequest, "bad_request")
		return false
	}
	return true
}
