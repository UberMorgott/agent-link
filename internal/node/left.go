package node

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// errOthers: another node took part in stored data.
var errOthers = errors.New("another node is in the data")

// aloneFiles is what the data folder of a project that never had another member
// holds (store, chatStore, seatStore, ...). Anything else, a corrupt file moved
// aside too (readRecord), leaves StoredLocal unsure.
var aloneFiles = []string{"attachments", attKeyFile, "autonomy.json", "chat_views.json", "chats", "inbox", "jobs", "last_sessions.json",
	"leases.json", "members.json", "node_id", "outbox", "pinned_sessions.json", projectMetaFile, "seats.json", "sent", "sessions", "sessions.json"}

// StoredLocal reports whether data folder dir, of a node that does not run, is
// provably of a local project: a seat is in it although the version that had it
// last keeps none in a network project (seatsLocalOnly), its member table names
// nobody else, a member that was removed included, and no stored message is from
// or for another node. A network project nobody joined yet has no such proof. An
// error: nobody can tell.
func StoredLocal(dir string) (bool, error) {
	for _, name := range []string{"node_id", "members.json", "seats.json"} {
		if st, err := os.Lstat(filepath.Join(dir, name)); err != nil {
			return false, err
		} else if !st.Mode().IsRegular() {
			return false, fmt.Errorf("unexpected %s", name)
		}
	}
	id, err := os.ReadFile(filepath.Join(dir, "node_id")) // #nosec G304 -- a folder of the app's own data
	if err != nil {
		return false, err
	}
	var members []Member
	var seats []Seat
	if err := errors.Join(readJSON(filepath.Join(dir, "members.json"), &members), readJSON(filepath.Join(dir, "seats.json"), &seats)); err != nil {
		return false, err
	}
	switch {
	case len(members) > 1:
		return false, nil
	case len(members) == 0 || members[0].Name == "" || members[0].ID == "" || members[0].ID != strings.TrimSpace(string(id)):
		return false, errors.New("the member table does not name its node")
	case !seatsLocalOnly(members[0].App) || !slices.ContainsFunc(seats, func(s Seat) bool { return s.ID != "" }):
		return false, errors.New("nothing in it says that it was local")
	}
	self := members[0].Name
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == dir {
			return err
		}
		return storedOwn(dir, path, d, self)
	})
	if errors.Is(err, errOthers) {
		return false, nil
	}
	return err == nil, err
}

// seatsLocalOnly reports whether version v of the app opens a network project
// only without its seats (dropSeats) and adds none (AddSeat): since 0.6.50.
func seatsLocalOnly(v string) bool {
	var major, minor, patch int
	if _, err := fmt.Sscanf(v, "%d.%d.%d", &major, &minor, &patch); err != nil || fmt.Sprintf("%d.%d.%d", major, minor, patch) != v {
		return false
	}
	return slices.Compare([]int{major, minor, patch}, []int{0, 6, 50}) >= 0
}

// storedOwn checks entry d at path in data folder dir of node self (StoredLocal).
func storedOwn(dir, path string, d fs.DirEntry, self string) error {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return err
	}
	at := strings.Split(rel, string(filepath.Separator))
	peers := at[0] == "sent" || at[0] == "outbox"
	switch {
	case !slices.Contains(aloneFiles, at[0]) || !d.IsDir() && !d.Type().IsRegular():
		return fmt.Errorf("unexpected %s", rel)
	case !peers && at[0] != "chats" && at[0] != "inbox":
		if d.IsDir() {
			return fs.SkipDir
		}
		return nil
	case d.IsDir() && peers && len(at) == 2 && at[1] != self:
		return errOthers
	case d.IsDir():
		return nil
	}
	var msgs []Message
	switch {
	case !strings.HasSuffix(rel, ".json"):
		return fmt.Errorf("unexpected %s", rel)
	case at[0] == "chats" && len(at) == 3 && at[2] == "chat.json":
		var c Chat
		if err := readJSON(path, &c); err != nil {
			return err
		}
		msgs = append(msgs, Message{From: self, Participants: c.Participants})
	case at[0] == "chats" && len(at) == 3 && at[2] == "held.json":
		var held map[string]Message
		if err := readJSON(path, &held); err != nil {
			return err
		}
		for _, m := range held {
			msgs = append(msgs, m)
		}
	case at[0] == "chats" && len(at) == 4 && at[2] == "messages", at[0] == "inbox" && len(at) == 2:
		var r struct {
			Message Message `json:"message"`
		}
		if err := readJSON(path, &r); err != nil {
			return err
		}
		msgs = append(msgs, r.Message)
	case peers && len(at) == 3:
		var m Message
		if err := readJSON(path, &m); err != nil {
			return err
		}
		msgs = append(msgs, m)
	default:
		return fmt.Errorf("unexpected %s", rel)
	}
	other := func(name string) bool { return name != self }
	for _, m := range msgs {
		switch {
		case m.From == "":
			return fmt.Errorf("no author in %s", rel)
		case other(m.From), m.To != "" && other(m.To), slices.ContainsFunc(m.Participants, other):
			return errOthers
		}
	}
	return nil
}
