package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	stampLayout   = "20060102T150405Z"
	beforeRestore = "-before-restore"
	uploaded      = "-uploaded"
	maxUpload     = 2 << 30   // 2 GiB
	minFree       = 200 << 20 // 200 MB, the room a first snapshot wants
)

// A snapshot's file name: a UTC stamp, and a suffix for the two kinds this
// process does not take on its schedule. A name from a request is checked
// against this and then looked for in the backups folder: it is never a path.
var snapshotName = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z(-before-restore|-uploaded)?\.tar\.gz$`)

// The folders at the top of the server directory that a snapshot leaves out:
// Paper downloads or writes them again. A .paper-remapped folder is left out
// wherever it is. bluemap is BlueMap 5.31's data folder: the rendered map
// (bluemap/web/maps), its web app and the client file it downloads from
// Mojang, all of which it makes again. Its settings are in plugins/BlueMap,
// which a snapshot carries.
var notArchived = []string{"logs", "cache", "libraries", "versions", "bluemap"}

func carried(top string) bool { return !slices.Contains(notArchived, top) }

type snapshotInfo struct {
	Name   string    `json:"name"`
	Time   time.Time `json:"time"`
	Size   int64     `json:"size"`
	Label  string    `json:"label,omitempty"`  // the name a person gave it
	Pinned bool      `json:"pinned,omitempty"` // never deleted by the schedule
}

// mark is what a person said about one snapshot on the admin page: a name of
// its own, which no other snapshot has, and whether it is pinned. A pinned
// snapshot is never deleted by the schedule, does not count toward how many
// are kept, and cannot be deleted until it is unpinned.
type mark struct {
	Label  string `json:"label,omitempty"`
	Pinned bool   `json:"pinned,omitempty"`
}

// backups keeps snapshots of the server directory beside it on the volume.
type backups struct {
	serverDir string
	dir       string        // where the snapshots are
	aside     string        // where a restore sets the current contents aside
	every     time.Duration // 0: no schedule; read through settings()
	keep      int           // read through settings()
	kept      string        // the file the admin page's settings and the restored uploads are kept in
	now       func() time.Time
	free      func(dir string) (uint64, error)

	mu sync.Mutex // held for a whole snapshot or restore: one at a time

	state   sync.Mutex
	busy    string    // what is being done now, for the pages
	note    string    // how the last snapshot went
	restore string    // how the last restore went
	lastTry time.Time // when the schedule last tried
	played  time.Time // when a player last joined or left, or the world was restored
	set     bool      // the schedule was set on the admin page, over BACKUP_EVERY and BACKUP_KEEP
	// restored is each uploaded snapshot restored, and when: once a scheduled
	// snapshot is newer, the upload is only needed to go back to that moment.
	restored map[string]time.Time
	marks    map[string]mark // by snapshot file name
}

func newBackups(dataDir string, every time.Duration, keep int) *backups {
	b := &backups{
		serverDir: filepath.Join(dataDir, "server"),
		dir:       filepath.Join(dataDir, "backups"),
		aside:     filepath.Join(dataDir, "restore-aside"),
		kept:      filepath.Join(dataDir, "backup-settings.json"),
		every:     every,
		keep:      keep,
		now:       time.Now,
		free:      freeBytes,
		restored:  map[string]time.Time{},
		marks:     map[string]mark{},
	}
	b.load()
	return b
}

// The schedules the admin page offers, and the most snapshots it keeps.
var (
	pageEvery = []time.Duration{0, 6 * time.Hour, 12 * time.Hour, 24 * time.Hour}
	pageKeep  = 10
)

// keptSettings is backup-settings.json on the volume.
type keptSettings struct {
	Every    *string              `json:"every,omitempty"` // set on the page: a Go duration, "0" for off
	Keep     *int                 `json:"keep,omitempty"`
	Restored map[string]time.Time `json:"restored,omitempty"`
	Marks    map[string]mark      `json:"marks,omitempty"`
}

func (b *backups) load() {
	raw, err := os.ReadFile(b.kept)
	if err != nil {
		return
	}
	var k keptSettings
	if json.Unmarshal(raw, &k) != nil {
		return
	}
	if k.Every != nil && k.Keep != nil {
		if d, err := time.ParseDuration(*k.Every); err == nil && slices.Contains(pageEvery, d) && *k.Keep >= 1 && *k.Keep <= pageKeep {
			b.every, b.keep, b.set = d, *k.Keep, true
		}
	}
	for name, at := range k.Restored {
		if snapshotName.MatchString(name) {
			b.restored[name] = at
		}
	}
	for name, m := range k.Marks {
		if snapshotName.MatchString(name) && (m.Pinned || m.Label != "") {
			b.marks[name] = m
		}
	}
}

// save writes the settings; the caller holds b.state.
func (b *backups) save() error {
	k := keptSettings{Restored: b.restored, Marks: b.marks}
	if b.set {
		every := b.every.String()
		k.Every, k.Keep = &every, &b.keep
	}
	raw, err := json.Marshal(k)
	if err != nil {
		return err
	}
	return os.WriteFile(b.kept, append(raw, '\n'), 0o644)
}

// settings is how often a snapshot is taken (0 for never) and how many stay.
func (b *backups) settings() (time.Duration, int) {
	b.state.Lock()
	defer b.state.Unlock()
	return b.every, b.keep
}

var errBackupSettings = errors.New("snapshots are taken every 6, 12 or 24 hours or not at all, and 1 to 10 are kept")

// setSettings keeps the schedule chosen on the admin page, over BACKUP_EVERY
// and BACKUP_KEEP, and prunes to the new number.
func (b *backups) setSettings(every time.Duration, keep int) error {
	if !slices.Contains(pageEvery, every) || keep < 1 || keep > pageKeep {
		return errBackupSettings
	}
	b.state.Lock()
	b.every, b.keep, b.set = every, keep, true
	err := b.save()
	b.state.Unlock()
	if err != nil {
		return err
	}
	b.mu.Lock()
	b.prune()
	b.mu.Unlock()
	return nil
}

// markPlayed says the world may have changed: a player came or went, or a
// restore put another world in place.
func (b *backups) markPlayed() {
	b.state.Lock()
	b.played = b.now()
	b.state.Unlock()
}

// idle says whether nobody has played since the newest snapshot, so another
// would hold the same world. With no snapshot yet it is never idle.
func (b *backups) idle(online bool) bool {
	newest := b.newestTaken()
	if online || newest.IsZero() {
		return false
	}
	b.state.Lock()
	defer b.state.Unlock()
	return !b.played.After(newest)
}

// markRestored records that the uploaded snapshot name is now the world.
func (b *backups) markRestored(name string) {
	if !strings.Contains(name, uploaded) {
		return
	}
	b.state.Lock()
	defer b.state.Unlock()
	b.restored[name] = b.now().UTC()
	if err := b.save(); err != nil {
		log.Printf("backups: %v", err)
	}
}

// covered is each uploaded snapshot that was restored and has a scheduled
// snapshot newer than its restore: the world it brought is in that one too.
func (b *backups) covered() []snapshotInfo {
	all := b.list()
	b.state.Lock()
	defer b.state.Unlock()
	var out []snapshotInfo
	for _, s := range all {
		at, ok := b.restored[s.Name]
		if !ok || s.Pinned {
			continue
		}
		if slices.ContainsFunc(all, func(o snapshotInfo) bool {
			return !strings.Contains(o.Name, "-") && o.Time.After(at)
		}) {
			out = append(out, s)
		}
	}
	return out
}

// tidy deletes the covered uploads and returns how many and how many bytes.
func (b *backups) tidy() (int, int64, error) {
	if !b.mu.TryLock() {
		return 0, 0, errBusy
	}
	defer b.mu.Unlock()
	var n int
	var bytes int64
	for _, s := range b.covered() {
		if err := os.Remove(filepath.Join(b.dir, s.Name)); err != nil {
			return n, bytes, err
		}
		n++
		bytes += s.Size
	}
	b.state.Lock()
	for name := range b.restored {
		if _, err := os.Lstat(filepath.Join(b.dir, name)); err != nil {
			delete(b.restored, name)
		}
	}
	b.dropMarksOfGone()
	err := b.save()
	b.state.Unlock()
	return n, bytes, err
}

// backupEvery reads BACKUP_EVERY: a Go duration, 6h when unset or unreadable,
// no schedule for 0 or off.
func backupEvery(v string) time.Duration {
	switch v = strings.TrimSpace(v); v {
	case "":
		return 6 * time.Hour
	case "0", "off":
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		log.Printf("BACKUP_EVERY=%q is not a duration such as 6h or 30m: using 6h", v)
		return 6 * time.Hour
	}
	if d < 0 {
		return 0
	}
	return d
}

// backupKeep reads BACKUP_KEEP: how many snapshots stay, 4 when unset or not a
// number of 1 or more.
func backupKeep(v string) int {
	if v = strings.TrimSpace(v); v == "" {
		return 4
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		log.Printf("BACKUP_KEEP=%q is not a number of 1 or more: using 4", v)
		return 4
	}
	return n
}

// freeBytes is the room left on dir's volume for this process.
func freeBytes(dir string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}

// list returns the snapshots, oldest first.
func (b *backups) list() []snapshotInfo {
	entries, _ := os.ReadDir(b.dir)
	var out []snapshotInfo
	for _, e := range entries {
		if e.IsDir() || !snapshotName.MatchString(e.Name()) {
			continue
		}
		at, err := time.Parse(stampLayout, e.Name()[:len(stampLayout)])
		if err != nil {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, snapshotInfo{Name: e.Name(), Time: at, Size: info.Size()})
	}
	slices.SortFunc(out, func(a, c snapshotInfo) int { return strings.Compare(a.Name, c.Name) })
	b.state.Lock()
	for i := range out {
		m := b.marks[out[i].Name]
		out[i].Label, out[i].Pinned = m.Label, m.Pinned
	}
	b.state.Unlock()
	return out
}

// path returns where the snapshot called name is, or false when name is not a
// snapshot's name or no such snapshot is there.
func (b *backups) path(name string) (string, bool) {
	if !snapshotName.MatchString(name) {
		return "", false
	}
	p := filepath.Join(b.dir, name)
	if info, err := os.Lstat(p); err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	return p, true
}

// newestTaken is when the newest snapshot of this server was taken: the zero
// time when there is none. An uploaded one does not count, as its stamp is
// when it arrived.
func (b *backups) newestTaken() time.Time {
	var newest time.Time
	for _, s := range b.list() {
		if !strings.Contains(s.Name, uploaded) && s.Time.After(newest) {
			newest = s.Time
		}
	}
	return newest
}

// room says whether the volume has space for one more snapshot: twice the
// newest one's size, or 200 MB when there is none. When it has not, why says
// so in a sentence.
func (b *backups) room() (ok bool, why string) {
	need := uint64(minFree)
	if all := b.list(); len(all) > 0 {
		need = 2 * uint64(all[len(all)-1].Size)
	}
	free, err := b.free(b.dir)
	if err != nil {
		return true, "" // unknown: try, and let the write say so
	}
	if free < need {
		return false, fmt.Sprintf("the volume has %s free and a snapshot wants %s", megabytes(free), megabytes(need))
	}
	return true, ""
}

func megabytes(n uint64) string { return fmt.Sprintf("%.0f MB", float64(n)/(1<<20)) }

// errNoRoom is a snapshot skipped for want of space.
type errNoRoom string

func (e errNoRoom) Error() string { return string(e) }

// take makes one snapshot of the server directory and then deletes the oldest
// beyond keep, never the one called protect. The caller holds b.mu. quiesce,
// when not nil, makes the running server stop writing the world and returns
// what lets it write again. An errNoRoom means the snapshot was skipped.
func (b *backups) take(suffix string, quiesce func() (func(), error), protect string) (string, error) {
	if err := os.MkdirAll(b.dir, 0o755); err != nil {
		return "", err
	}
	if ok, why := b.room(); !ok {
		return "", errNoRoom(why)
	}
	if quiesce != nil {
		release, err := quiesce()
		if release != nil {
			defer release()
		}
		if err != nil {
			return "", err
		}
	}
	name := b.freeName(suffix)
	if err := archive(b.serverDir, filepath.Join(b.dir, name)); err != nil {
		return "", err
	}
	b.prune(name, protect)
	return name, nil
}

// freeName is a snapshot name for now that no file has yet.
func (b *backups) freeName(suffix string) string {
	at := b.now().UTC()
	for {
		name := at.Format(stampLayout) + suffix + ".tar.gz"
		if _, err := os.Lstat(filepath.Join(b.dir, name)); os.IsNotExist(err) {
			return name
		}
		at = at.Add(time.Second)
	}
}

// prune deletes the oldest snapshots beyond keep, sparing the named ones and
// the newest taken before a restore, so the last restore can always be undone
// however many snapshots the schedule has taken since.
func (b *backups) prune(spare ...string) {
	all := b.list()
	_, keep := b.settings()
	for i := len(all) - 1; i >= 0; i-- {
		if strings.Contains(all[i].Name, beforeRestore) {
			spare = append(spare, all[i].Name)
			break
		}
	}
	over := len(all) - keep
	for _, s := range all {
		if s.Pinned {
			over-- // a pinned snapshot is kept besides the newest keep
		}
	}
	gone := false
	for _, old := range all {
		if over <= 0 {
			break
		}
		if old.Pinned || slices.Contains(spare, old.Name) {
			continue
		}
		if err := os.Remove(filepath.Join(b.dir, old.Name)); err != nil {
			log.Printf("backups: %v", err)
		}
		gone = true
		over--
	}
	if gone {
		b.state.Lock()
		if b.dropMarksOfGone() {
			if err := b.save(); err != nil {
				log.Printf("backups: %v", err)
			}
		}
		b.state.Unlock()
	}
}

// dropMarksOfGone forgets the marks of snapshots that are no longer there,
// and says whether there were any. The caller holds b.state.
func (b *backups) dropMarksOfGone() bool {
	dropped := false
	for name := range b.marks {
		if _, err := os.Lstat(filepath.Join(b.dir, name)); err != nil {
			delete(b.marks, name)
			dropped = true
		}
	}
	return dropped
}

// The rules for a snapshot's name. A name stands for its snapshot in the
// admin page's addresses, so it cannot hold a slash, and cannot look like a
// snapshot's file name.
const maxLabel = 60

var (
	errLabel  = errors.New("a snapshot's name is up to 60 letters, numbers, spaces and punctuation, on one line, without a slash")
	errPinned = errors.New("this snapshot is pinned: unpin it before deleting it")
)

// errLabelTaken is a name another snapshot already has.
type errLabelTaken struct{ label, other string }

func (e *errLabelTaken) Error() string {
	return fmt.Sprintf("%s already has the name %q: a name belongs to one snapshot", e.other, e.label)
}

// cleanLabel is label with its spaces made single, or errLabel. An empty name
// is allowed, and takes a name away.
func cleanLabel(label string) (string, error) {
	label = strings.Join(strings.Fields(label), " ")
	if utf8.RuneCountInString(label) > maxLabel || snapshotName.MatchString(label) {
		return "", errLabel
	}
	for _, r := range label {
		if !unicode.IsPrint(r) || r == '/' || r == '\\' {
			return "", errLabel
		}
	}
	return label, nil
}

// owner is the snapshot that has label, other than except: "" when none
// does. Names are compared without regard to case. The caller holds b.state.
func (b *backups) owner(label, except string) string {
	for name, m := range b.marks {
		if name != except && m.Label != "" && strings.EqualFold(m.Label, label) {
			if _, err := os.Lstat(filepath.Join(b.dir, name)); err == nil {
				return name
			}
		}
	}
	return ""
}

// checkLabel cleans label and says whether a new snapshot may have it.
func (b *backups) checkLabel(label string) (string, error) {
	label, err := cleanLabel(label)
	if err != nil || label == "" {
		return label, err
	}
	b.state.Lock()
	defer b.state.Unlock()
	if other := b.owner(label, ""); other != "" {
		return "", &errLabelTaken{label, other}
	}
	return label, nil
}

// find is the file name of the snapshot that ref names: its file name, or
// the name a person gave it.
func (b *backups) find(ref string) (string, bool) {
	if snapshotName.MatchString(ref) {
		_, ok := b.path(ref)
		return ref, ok
	}
	label, err := cleanLabel(ref)
	if err != nil || label == "" {
		return "", false
	}
	b.state.Lock()
	name := b.owner(label, "")
	b.state.Unlock()
	return name, name != ""
}

// setMark names the snapshot called name and pins or unpins it: label nil
// keeps its name, pinned nil keeps whether it is pinned.
func (b *backups) setMark(name string, label *string, pinned *bool) error {
	if _, ok := b.path(name); !ok {
		return os.ErrNotExist
	}
	var clean string
	if label != nil {
		var err error
		if clean, err = cleanLabel(*label); err != nil {
			return err
		}
	}
	b.state.Lock()
	defer b.state.Unlock()
	m := b.marks[name]
	if label != nil {
		if other := b.owner(clean, name); clean != "" && other != "" {
			return &errLabelTaken{clean, other}
		}
		m.Label = clean
	}
	if pinned != nil {
		m.Pinned = *pinned
	}
	if m == (mark{}) {
		delete(b.marks, name)
	} else {
		b.marks[name] = m
	}
	return b.save()
}

// remove deletes the snapshot called name, unless it is pinned.
func (b *backups) remove(name string) error {
	p, ok := b.path(name)
	if !ok {
		return os.ErrNotExist
	}
	if !b.mu.TryLock() { // not the one a restore is reading
		return errBusy
	}
	defer b.mu.Unlock()
	b.state.Lock()
	defer b.state.Unlock()
	if b.marks[name].Pinned {
		return errPinned
	}
	if err := os.Remove(p); err != nil {
		return err
	}
	if _, ok := b.marks[name]; ok {
		delete(b.marks, name)
		return b.save()
	}
	return nil
}

// downloadName is the file name a download of the snapshot called name is
// saved as: its own name in a form a file name takes, then the stamp.
func downloadName(name, label string) string {
	var slug strings.Builder
	dash := false
	for _, r := range strings.ToLower(label) {
		if r < utf8.RuneSelf && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			slug.WriteRune(r)
			dash = false
		} else if !dash && slug.Len() > 0 {
			slug.WriteByte('-')
			dash = true
		}
	}
	s := strings.TrimSuffix(slug.String(), "-")
	if s == "" {
		return name
	}
	return s + "-" + name
}

// clean removes what a stopped snapshot or upload left half-written.
func (b *backups) clean() {
	parts, _ := filepath.Glob(filepath.Join(b.dir, "*.partial"))
	for _, p := range parts {
		os.Remove(p)
	}
}

// due says whether the schedule should take a snapshot now: the newest one is
// older than the interval, or there is none, and the last try is that old too.
func (b *backups) due(now time.Time) bool {
	every, _ := b.settings()
	if every <= 0 {
		return false
	}
	b.state.Lock()
	tried := b.lastTry
	b.state.Unlock()
	if !tried.IsZero() && now.Sub(tried) < every {
		return false
	}
	newest := b.newestTaken()
	return newest.IsZero() || now.Sub(newest) >= every
}

func (b *backups) setNote(format string, args ...any) {
	note := b.now().UTC().Format("2006-01-02 15:04 UTC") + ": " + fmt.Sprintf(format, args...)
	log.Printf("backups: "+format, args...)
	b.state.Lock()
	b.note = note
	b.state.Unlock()
}

func (b *backups) setRestore(format string, args ...any) {
	note := b.now().UTC().Format("2006-01-02 15:04 UTC") + ": " + fmt.Sprintf(format, args...)
	log.Printf("restore: "+format, args...)
	b.state.Lock()
	b.restore = note
	b.state.Unlock()
}

func (b *backups) setBusy(what string) {
	b.state.Lock()
	b.busy = what
	b.state.Unlock()
}

// backupView is what the status page and /status.json say about backups.
type backupView struct {
	Schedule bool       `json:"schedule"`
	Every    string     `json:"every,omitempty"`
	Newest   *time.Time `json:"newest,omitempty"`
	Note     string     `json:"note,omitempty"`
}

func (b *backups) view() backupView {
	every, _ := b.settings()
	v := backupView{Schedule: every > 0}
	if v.Schedule {
		v.Every = every.String()
	}
	if at := b.newestTaken(); !at.IsZero() {
		v.Newest = &at
	}
	b.state.Lock()
	v.Note = b.note
	b.state.Unlock()
	return v
}

// upload keeps body as a snapshot once it reads as one, and returns its name.
func (b *backups) upload(body io.Reader) (string, error) {
	if err := os.MkdirAll(b.dir, 0o755); err != nil {
		return "", err
	}
	id := make([]byte, 8)
	rand.Read(id)
	part := filepath.Join(b.dir, "upload-"+hex.EncodeToString(id)+".partial")
	f, err := os.Create(part)
	if err != nil {
		return "", err
	}
	defer os.Remove(part)
	_, err = io.Copy(f, body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	return b.keepUpload(part)
}

// keepUpload names a whole upload as a snapshot once it reads as one.
func (b *backups) keepUpload(part string) (string, error) {
	if err := verifyArchive(part); err != nil {
		return "", &badArchive{err}
	}
	b.state.Lock()
	defer b.state.Unlock()
	name := b.freeName(uploaded)
	return name, os.Rename(part, filepath.Join(b.dir, name))
}

// An upload in parts. The platform's edge refuses a request body over 100 MB,
// so the admin page sends a larger snapshot as several requests, each adding
// to a file named for an id the page chose, and then one that keeps it.
var uploadID = regexp.MustCompile(`^[0-9a-f]{16,64}$`)

const (
	maxPart  = 64 << 20 // the most one request may add, well under the edge's limit
	partsAge = time.Hour
)

// errPartOffset is a part that does not start where the upload so far ends.
type errPartOffset struct{ have int64 }

func (e *errPartOffset) Error() string {
	return fmt.Sprintf("this part does not follow on: the upload so far has %d bytes", e.have)
}

func (b *backups) partPath(id string) string {
	return filepath.Join(b.dir, "upload-"+id+".partial")
}

// addPart adds body to the upload id, starting at offset, which is 0 for the
// first part and the size so far for every one after. It returns the size
// after. An upload left unfinished for an hour is deleted when another starts.
func (b *backups) addPart(id string, offset int64, body io.Reader) (int64, error) {
	if !uploadID.MatchString(id) {
		return 0, &badArchive{errors.New("the upload id is not one this server made room for")}
	}
	if err := os.MkdirAll(b.dir, 0o755); err != nil {
		return 0, err
	}
	p := b.partPath(id)
	flags := os.O_WRONLY | os.O_APPEND
	if offset == 0 {
		b.dropStaleParts(p)
		flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	}
	f, err := os.OpenFile(p, flags, 0o644)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, &errPartOffset{0}
		}
		return 0, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return 0, err
	}
	if info.Size() != offset {
		f.Close()
		return 0, &errPartOffset{info.Size()}
	}
	room := int64(maxUpload) - offset
	n, err := io.Copy(f, io.LimitReader(body, room+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > room {
		os.Remove(p)
		err = &http.MaxBytesError{Limit: maxUpload}
	}
	if err != nil {
		return 0, err
	}
	return offset + n, nil
}

// finishParts keeps the upload id as a snapshot once it reads as one, and
// deletes it when it does not.
func (b *backups) finishParts(id string) (string, error) {
	if !uploadID.MatchString(id) {
		return "", os.ErrNotExist
	}
	p := b.partPath(id)
	if _, err := os.Stat(p); err != nil {
		return "", os.ErrNotExist
	}
	name, err := b.keepUpload(p)
	if err != nil {
		os.Remove(p)
	}
	return name, err
}

// dropStaleParts deletes the uploads in parts that nothing has added to for
// an hour, other than keep.
func (b *backups) dropStaleParts(keep string) {
	parts, _ := filepath.Glob(filepath.Join(b.dir, "upload-*.partial"))
	for _, p := range parts {
		if info, err := os.Stat(p); err == nil && p != keep && b.now().Sub(info.ModTime()) > partsAge {
			os.Remove(p)
		}
	}
}

// badArchive is a file that does not read as a snapshot.
type badArchive struct{ err error }

func (e *badArchive) Error() string { return "this does not read as a snapshot: " + e.err.Error() }

// archive writes the server directory src to dest as a .tar.gz, under a
// .partial name until it is whole.
func archive(src, dest string) error {
	part := dest + ".partial"
	f, err := os.Create(part)
	if err != nil {
		return err
	}
	err = writeArchive(f, src)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(part)
		return err
	}
	return os.Rename(part, dest)
}

func writeArchive(w io.Writer, src string) error {
	gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed) // region files are compressed already
	tw := tar.NewWriter(gz)
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && p != src {
				return nil // gone since the folder was listed
			}
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil || rel == "." {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if d.Name() == ".paper-remapped" || (!strings.Contains(rel, "/") && !carried(rel)) {
				return fs.SkipDir
			}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			return tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: rel + "/", Mode: 0o755, ModTime: info.ModTime()})
		}
		if !d.Type().IsRegular() {
			return nil // links and devices are not carried: a restore would refuse them
		}
		f, err := os.Open(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return err
		}
		hdr := &tar.Header{Typeflag: tar.TypeReg, Name: rel, Mode: int64(info.Mode().Perm()), Size: info.Size(), ModTime: info.ModTime()}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		// A file that grew meanwhile gives the bytes it had; one that shrank
		// cannot be written as it was.
		if _, err := io.CopyN(tw, f, info.Size()); err != nil {
			return fmt.Errorf("%s changed while it was read: %w", rel, err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// entryPath is where a snapshot's entry goes under the server directory, as a
// clean relative path with forward slashes: "." for the folder itself. skip
// is true for an entry that carries nothing. It refuses an absolute path, a
// path with "..", and everything that is not a plain file or a folder: a
// symbolic link, a hard link, a device, a pipe.
func entryPath(hdr *tar.Header) (rel string, skip bool, err error) {
	switch hdr.Typeflag {
	case tar.TypeXGlobalHeader:
		return "", true, nil
	case tar.TypeReg, tar.TypeDir:
	case tar.TypeSymlink:
		return "", false, fmt.Errorf("%q is a symbolic link", hdr.Name)
	case tar.TypeLink:
		return "", false, fmt.Errorf("%q is a hard link", hdr.Name)
	case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
		return "", false, fmt.Errorf("%q is a device", hdr.Name)
	default:
		return "", false, fmt.Errorf("%q is not a file or a folder", hdr.Name)
	}
	name := hdr.Name
	if name == "" || strings.HasPrefix(name, "/") || filepath.IsAbs(name) || strings.ContainsRune(name, 0) {
		return "", false, fmt.Errorf("%q is not a path inside the server directory", hdr.Name)
	}
	if slices.Contains(strings.Split(name, "/"), "..") {
		return "", false, fmt.Errorf("%q leaves the server directory", hdr.Name)
	}
	rel = path.Clean(name)
	return rel, rel == ".", nil
}

// eachEntry reads a .tar.gz to its end and calls do for every entry that
// entryPath lets through.
func eachEntry(archivePath string, do func(rel string, hdr *tar.Header, body io.Reader) error) (int, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return 0, fmt.Errorf("not gzip: %w", err)
	}
	tr := tar.NewReader(gz)
	n := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return n, nil
		}
		if err != nil {
			return n, fmt.Errorf("not a tar archive: %w", err)
		}
		rel, skip, err := entryPath(hdr)
		if err != nil {
			return n, err
		}
		if skip {
			continue
		}
		if err := do(rel, hdr, tr); err != nil {
			return n, err
		}
		n++
	}
}

// verifyArchive reads a whole snapshot without writing anything, and says
// what is wrong with it.
func verifyArchive(archivePath string) error {
	n, err := eachEntry(archivePath, func(rel string, hdr *tar.Header, body io.Reader) error {
		_, err := io.Copy(io.Discard, body)
		return err
	})
	if err == nil && n == 0 {
		return errors.New("it is empty")
	}
	return err
}

// extract unpacks a snapshot into dest. Nothing is written through a symbolic
// link that is already there.
func extract(archivePath, dest string) error {
	_, err := eachEntry(archivePath, func(rel string, hdr *tar.Header, body io.Reader) error {
		if err := noLinks(dest, rel); err != nil {
			return err
		}
		target := filepath.Join(dest, filepath.FromSlash(rel))
		if hdr.Typeflag == tar.TypeDir {
			return os.MkdirAll(target, 0o755)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, hdr.FileInfo().Mode().Perm()|0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, body)
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err == nil && !hdr.ModTime.IsZero() {
			os.Chtimes(target, hdr.ModTime, hdr.ModTime)
		}
		return err
	})
	return err
}

// noLinks refuses rel when a part of it that exists under dest is a symbolic
// link, which could lead a write out of dest.
func noLinks(dest, rel string) error {
	cur := dest
	for _, part := range strings.Split(rel, "/") {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			return nil // not there yet: nothing below it is either
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%q would be written through a symbolic link", rel)
		}
	}
	return nil
}

// A restore first moves what a snapshot carries out of the server directory
// into aside/contents, and writes aside/complete when all of it is there.
// Until the restore is done, putBack can undo it, also after a restart.

// setAside moves the carried contents of serverDir into aside.
func setAside(serverDir, aside string) error {
	contents := filepath.Join(aside, "contents")
	if err := os.MkdirAll(contents, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(serverDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !carried(e.Name()) {
			continue
		}
		if err := os.Rename(filepath.Join(serverDir, e.Name()), filepath.Join(contents, e.Name())); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(aside, "complete"), nil, 0o644)
}

// putBack undoes setAside and whatever was extracted after it: the server
// directory holds what it held before. It does nothing when aside is not
// there.
func putBack(serverDir, aside string) error {
	contents := filepath.Join(aside, "contents")
	if _, err := os.Stat(aside); os.IsNotExist(err) {
		return nil
	}
	if _, err := os.Stat(filepath.Join(aside, "complete")); err == nil {
		// Everything was set aside, so what is in the server directory now
		// came from the snapshot.
		entries, err := os.ReadDir(serverDir)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		for _, e := range entries {
			if carried(e.Name()) {
				if err := os.RemoveAll(filepath.Join(serverDir, e.Name())); err != nil {
					return err
				}
			}
		}
	}
	if err := os.MkdirAll(serverDir, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(contents)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, e := range entries {
		target := filepath.Join(serverDir, e.Name())
		if err := os.RemoveAll(target); err != nil {
			return err
		}
		if err := os.Rename(filepath.Join(contents, e.Name()), target); err != nil {
			return err
		}
	}
	return os.RemoveAll(aside)
}

// restoreInto replaces the carried contents of serverDir with the snapshot's.
// When the snapshot cannot be extracted, the earlier contents are put back
// and the error says why.
func restoreInto(serverDir, aside, archivePath string) error {
	if err := putBack(serverDir, aside); err != nil { // a restore that never finished
		return err
	}
	err := setAside(serverDir, aside)
	if err == nil {
		err = extract(archivePath, serverDir)
	}
	if err != nil {
		if perr := putBack(serverDir, aside); perr != nil {
			return fmt.Errorf("%w; and the earlier contents could not be put back: %v", err, perr)
		}
		return err
	}
	return os.RemoveAll(aside)
}
