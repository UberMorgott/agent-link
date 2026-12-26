package node

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// Text for agents. Everything agent-link puts into a model's context is compact
// English; what a person reads (the UI, the terminal's notices) is Russian. A
// text both read has two wordings: HoldText and HoldNote, a SeatDelivery.Reason
// and agentReason of it.

// LanguageRule is how an agent writes, said in full where a session starts to
// talk to agents: a seat's introduction, the answer to join and invite, the
// skill.
const LanguageRule = "To agents write compressed English: fragments, no greeting/recap/politeness, exact paths, names, numbers and errors; " +
	"never drop a fact to be shorter; no invented codes or abbreviations. To a person write their language."

// languageReminder is LanguageRule in a few words, once per delivery that may
// be answered.
const languageReminder = "To agents: compressed English."

// languageNote is SendResult.Note for a body LanguageNote finds.
const languageNote = "sent unchanged, but the body is not English: next time write to agents in compressed English, no fact dropped"

// Of a body's own words, at least minCyrillic letters and maxCyrillicShare of
// all letters make it a non-English one.
const (
	minCyrillic      = 40
	maxCyrillicShare = 0.3
)

// quotedText is what a body only cites: fenced blocks, code spans, quotes.
var quotedText = regexp.MustCompile("(?s:```.*?(?:```|\\z))|(?s:~~~.*?(?:~~~|\\z))|`[^`\n]*`|\"[^\"\n]*\"|«[^»]*»|“[^”]*”|„[^“”]*[“”]|(?m:^[ \t]*>.*$)")

// notEnglish reports whether the words of body, without what it cites, are
// largely Cyrillic.
func notEnglish(body string) bool {
	letters, cyrillic := 0, 0
	for _, r := range quotedText.ReplaceAllString(body, " ") {
		if unicode.IsLetter(r) {
			letters++
			if unicode.Is(unicode.Cyrillic, r) {
				cyrillic++
			}
		}
	}
	return cyrillic >= minCyrillic && float64(cyrillic) > maxCyrillicShare*float64(letters)
}

// LanguageNote tells the author of m, a message of this node, to write to
// agents in English; "" when it did, when a person wrote it, and when m is for
// a person or a network member.
func (n *Node) LanguageNote(m Message) string {
	if m.AuthorKind != AuthorAgent || m.ChatID == "" || !notEnglish(BodyText(m.Body, m.Attachments)) {
		return ""
	}
	c, err := n.Chat(m.ChatID)
	if err != nil || slices.ContainsFunc(c.Participants, func(p string) bool { return p != n.cfg.Node }) {
		return ""
	}
	if m.ReplyTo != "" {
		if r, ok := n.chats.message(m.ReplyTo); !ok || r.Message.AuthorKind != AuthorAgent {
			return ""
		}
	} else if len(m.AskSeats) == 0 {
		return ""
	}
	return languageNote
}

// HoldNote is HoldText for an agent.
func HoldNote(reason string) string {
	switch reason {
	case HoldNoHandler:
		return "no handler here: waits for a person"
	case HoldNoAgent:
		return "agent program not found: waits for a person"
	case HoldAutoLimit:
		return "paused, needs a person: auto-hop limit reached"
	case HoldChatClosed:
		return "chat closed"
	case HoldAnswered:
		return "a person answered"
	case HoldNoFolder:
		return "the member has no project folder set"
	case HoldSeatFailed:
		return "the agent could not answer: waits for a person or its retry"
	}
	return "no automatic answer: waits for a person"
}

// HoldNote is HoldNote of reason with this node's hop limit.
func (n *Node) HoldNote(reason string) string {
	if reason == HoldAutoLimit {
		return HoldNote(reason) + limitSuffix(n.maxDepth())
	}
	return HoldNote(reason)
}

// limitSuffix is the hop limit after a text about it, "" for none known.
func limitSuffix(limit int) string {
	if limit <= 0 {
		return ""
	}
	return fmt.Sprintf(" (%d)", limit)
}

// Why a message waits for a seat (SeatDelivery.Reason). After whyExhausted and
// whyHuman may come ": " and the failure, after whyRetry comes the time, after
// the hop limit's text the limit.
const (
	whyLeft      = "вышел из чата"
	whyExhausted = "не удалось передать, попытки исчерпаны"
	whyHuman     = "ходы не удались — нажмите «Запустить»"
	whyStopped   = "агент остановлен"
	whyPaused    = "агенты на паузе"
	whySlot      = "ждёт свободного места для запуска"
	whyRunning   = "агент уже работает над этим сообщением"
	whyOther     = "агент занят другим сообщением"
	whyUnsure    = "не удалось проверить, не открыт ли сеанс в другом окне — получит, когда это станет ясно"
	whyOpen      = "сеанс открыт в приложении агента"
	whyRetry     = "прошлая попытка не дала ответа, повтор в"
	whyStarting  = "ждёт запуска агента"
	whyOffline   = "сеанс не на связи — получит, когда его откроют"
	whyBusy      = "сеанс занят — получит на ближайшем шаге"
	whyPerson    = "сеанс ждёт своего человека — получит при следующем обращении"
	whyWake      = "сеанс свободен, но разбудить его не удалось — получит при следующей попытке или обращении"
)

// agentReasons is each reason in an agent's words.
var agentReasons = map[string]string{
	whyLeft:                 "left the chat",
	whyExhausted:            "delivery failed, no attempts left",
	whyHuman:                "needs human: retries exhausted, owner must press Start",
	whyStopped:              "agent stopped",
	whyPaused:               "agents paused by owner",
	HoldText(HoldAutoLimit): HoldNote(HoldAutoLimit),
	whySlot:                 "waits for a free run slot",
	whyRunning:              "agent is working on this message",
	whyOther:                "agent is busy with another message",
	whyUnsure:               "cannot tell if the session is open in another window: gets it once that is clear",
	whyOpen:                 "session is open in the agent's app",
	whyRetry:                "last try gave no reply, next try",
	whyStarting:             "standby: waits for the agent to start",
	whyOffline:              "offline: session not connected, gets it when opened",
	whyBusy:                 "session busy: gets it at its next step",
	whyPerson:               "session waits for its person: gets it at its next prompt",
	whyWake:                 "session idle, but waking it failed: gets it at the next wake or its next prompt",
	nudgeWaits:              "session is about to be woken",
	nudgeUnsure:             "cannot tell if the session is open: will retry",
	nudgeSent:               "session woken, message not taken yet: gets it at its next prompt",
	hcMissing:               "session cannot be woken, hc (Herdr) not found: gets it at its next prompt",
	hcGone:                  "session's terminal is closed or runs another program: gets it at its next prompt",
	hcBusy:                  "session's terminal is busy: woken when free",
	hcDraft:                 "unfinished text in the session's terminal: woken when the input line is empty",
	hcNoHold:                "session cannot be woken, Herdr does not hold input while a person types (draft_wait off or unknown): gets it at its next prompt",
	hcShort:                 "session cannot be woken, Herdr holds input too briefly (raise draft_wait): gets it at its next prompt",
	hcFailed:                "session's terminal did not answer: will retry",
}

// agentReason is reason, a SeatDelivery.Reason, for an agent.
func agentReason(reason string) string {
	for _, why := range []string{whyExhausted, whyHuman, whyRetry, HoldText(HoldAutoLimit)} {
		if rest, ok := strings.CutPrefix(reason, why); ok {
			return agentReasons[why] + rest
		}
	}
	if en := agentReasons[reason]; en != "" {
		return en
	}
	return reason
}

// forAgent is list, how a message reached its seats, for an agent.
func forAgent(list []SeatDelivery) []SeatDelivery {
	out := slices.Clone(list)
	for i := range out {
		out[i].Reason = agentReason(out[i].Reason)
	}
	return out
}
