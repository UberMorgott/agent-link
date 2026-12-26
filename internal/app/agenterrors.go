package app

// agentErrors are the refusals of the calls only an agent makes (discuss, join,
// leave, invite): they land in its context, so they are English, not the UI's
// Russian (uiStrings).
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
}
