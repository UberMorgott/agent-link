package app

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"github.com/UberMorgott/agent-link/internal/config"
	"github.com/UberMorgott/agent-link/internal/settings"
)

// Only a local scope marker permits deleting a folder in .left after leftKeptFor.
// A network project with a stale seat can look just like a local project.
const (
	leftKeptFor = 7 * 24 * time.Hour
	// leftDeletes bounds the folders one run deletes.
	leftDeletes = 500
	// leftScopeFile, in left data, holds its binding's scope (settings.ProjectScope*).
	leftScopeFile = "left_scope"
	// leftUnknown there: nobody can tell, so the data stays for good.
	leftUnknown = "unknown"
)

// leftName is the name moveToLeft gives: <pid>-<unix>[-n].
var leftName = regexp.MustCompile(`^([A-Z2-7]{26})-([0-9]{1,11})(-[0-9]+)?$`)

func (a *App) leftRoot() string { return filepath.Join(a.projectsRoot(), ".left") }

// leftSweep counts what a run of sweepLeft did.
type leftSweep struct {
	deleted, young int
	// Network (shared) and unmarked or invalid (unsure) folders stay.
	// Failed deletions are retried.
	shared, unsure, failed int
}

// sweepLeft deletes the left data that is due by the clock now. It holds no lock:
// nothing uses a left folder. The clock is checked as for the threads' deletion,
// by the Tick just before (deleteDeadThreads): after a jump the days of every
// folder count from it.
func (a *App) sweepLeft(ctx context.Context, now func() time.Time) (s leftSweep) {
	start := now().Round(0)
	steady, ok := a.threads.Steady(start)
	if !ok {
		return s
	}
	dir := a.leftRoot()
	if st, err := os.Lstat(dir); err != nil || !st.IsDir() { // none yet, or a link elsewhere
		return s
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		a.log.Warn("left project data not swept", "err", err)
		return s
	}
	defer func() { _ = root.Close() }()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		a.log.Warn("left project data not swept", "err", err)
		return s
	}
	for _, e := range entries {
		if s.deleted >= leftDeletes || ctx.Err() != nil || now().Round(0).Sub(start).Abs() >= time.Hour {
			break
		}
		m := leftName.FindStringSubmatch(e.Name())
		if len(m) == 0 || !config.ValidProjectID(m[1]) || !e.IsDir() { // a link is no folder
			s.unsure++
			continue
		}
		unix, _ := strconv.ParseInt(m[2], 10, 64)
		at := time.Unix(unix, 0)
		if steady.After(at) {
			at = steady
		}
		if start.Sub(at) < leftKeptFor {
			s.young++
			continue
		}
		scope, err := readLeftScope(root, e.Name())
		switch {
		case err == nil && scope == settings.ProjectScopeNetwork:
			s.shared++
		case err == nil && scope == settings.ProjectScopeLocal:
			if err := deleteLeft(root, e.Name()); err != nil {
				a.log.Debug("delete left project data", "dir", e.Name(), "err", err)
				s.failed++
				continue
			}
			s.deleted++
		default:
			s.unsure++
		}
	}
	return s
}

// markLeft notes scope in project data folder name of root; made
// reports that it wrote the note. One that is there already is never written to:
// one that says otherwise is replaced by leftUnknown, which keeps the data.
func markLeft(root *os.Root, name, scope string) (made bool, err error) {
	file := filepath.Join(name, leftScopeFile)
	f, err := root.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		if old, err := readLeftScope(root, name); err == nil && old == scope {
			return false, nil
		}
		if err := root.Remove(file); err != nil {
			return false, err
		}
		scope = leftUnknown
		f, err = root.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	}
	if err != nil {
		return false, err
	}
	_, err = f.WriteString(scope)
	return true, errors.Join(err, f.Close())
}

// readLeftScope is the scope noted in folder name of root; a link is no note.
func readLeftScope(root *os.Root, name string) (string, error) {
	file := filepath.Join(name, leftScopeFile)
	st, err := root.Lstat(file)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", errors.New("the scope of left data is no file")
	}
	scope, err := root.ReadFile(file)
	return string(scope), err
}

// deleteLeft deletes local folder name of root, no link in it followed. The note
// of its scope goes last, so that a later run goes on with a deletion cut off.
func deleteLeft(root *os.Root, name string) error {
	scope, err := readLeftScope(root, name)
	if err != nil {
		return err
	}
	if scope != settings.ProjectScopeLocal {
		return errors.New("left data is not marked local")
	}
	entries, err := fs.ReadDir(root.FS(), name)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() == leftScopeFile {
			continue
		}
		if err := root.RemoveAll(filepath.Join(name, e.Name())); err != nil {
			return err
		}
	}
	return root.RemoveAll(name)
}

// logLeft logs run s in one line when it deleted anything or what stays for good
// is not what the run before kept; it returns what this one kept.
func (a *App) logLeft(s, before leftSweep) (kept leftSweep) {
	kept = s
	kept.deleted, kept.young = 0, 0
	if s.deleted > 0 || kept != before {
		a.log.Info("left project data swept", "deleted", s.deleted, "not_due", s.young,
			"kept_shared", s.shared, "kept_unsure", s.unsure, "failed", s.failed)
	}
	return kept
}
