package peer

import (
	"fmt"
	"os/user"
	"slices"
	"strconv"
	"strings"
)

// Allow is an administrator's list of who may use a feature. Entries are
// "user:NAME", "group:NAME", "uid:N" and "gid:N", or the single entry "*"
// for every lab user. An empty list allows nobody but root.
type Allow struct {
	all     bool
	entries []entry
}

type entry struct {
	kind string // "user", "group", "uid" or "gid"
	name string
	id   uint32
}

// The lookups Allow uses, replaced by tests.
var (
	lookupUser  = func(name string) (string, error) { u, err := user.Lookup(name); return uidOf(u, err) }
	lookupGroup = func(name string) (string, error) {
		g, err := user.LookupGroup(name)
		if err != nil {
			return "", err
		}
		return g.Gid, nil
	}
	userGroups = func(uid string) ([]string, error) {
		u, err := user.LookupId(uid)
		if err != nil {
			return nil, err
		}
		return u.GroupIds()
	}
)

func uidOf(u *user.User, err error) (string, error) {
	if err != nil {
		return "", err
	}
	return u.Uid, nil
}

// ParseAllow validates list's syntax. Names are looked up at each check,
// so later changes to the user and group databases apply without a
// restart; a name that doesn't resolve then matches nobody, and
// Unresolved reports it. A missing user, or a directory service that
// isn't up yet, never stops the daemon starting.
func ParseAllow(list []string) (Allow, error) {
	var a Allow
	for _, item := range list {
		if item == "*" {
			if len(list) != 1 {
				return Allow{}, fmt.Errorf(`"*" must be the only entry`)
			}
			a.all = true
			continue
		}
		kind, value, ok := strings.Cut(item, ":")
		if !ok || value == "" || strings.ContainsAny(value, ": \t\r\n\x00") {
			return Allow{}, fmt.Errorf("invalid entry %q: want user:NAME, group:NAME, uid:N, gid:N or *", item)
		}
		ent := entry{kind: kind}
		switch kind {
		case "gid", "uid":
			n, err := strconv.ParseUint(value, 10, 32)
			if err != nil {
				return Allow{}, fmt.Errorf("entry %q: not a number", item)
			}
			ent.id = uint32(n)
		case "group", "user":
			ent.name = value
		default:
			return Allow{}, fmt.Errorf("invalid entry %q: want user:NAME, group:NAME, uid:N, gid:N or *", item)
		}
		a.entries = append(a.entries, ent)
	}
	return a, nil
}

// Unresolved lists the user and group entries whose names don't resolve
// now, which match nobody.
func (a Allow) Unresolved() []string {
	var out []string
	for _, ent := range a.entries {
		lookup := lookupUser
		switch ent.kind {
		case "group":
			lookup = lookupGroup
		case "user":
		default:
			continue
		}
		if _, err := lookup(ent.name); err != nil {
			out = append(out, ent.kind+":"+ent.name)
		}
	}
	return out
}

// Empty reports whether the list allows nobody but root.
func (a Allow) Empty() bool { return !a.all && len(a.entries) == 0 }

// Permits reports whether id may use the feature. Root always may. A name
// that no longer resolves matches nobody.
func (a Allow) Permits(id Identity) bool {
	if id.UID == 0 || a.all {
		return true
	}
	uid := strconv.FormatUint(uint64(id.UID), 10)
	var groups []string
	for _, g := range id.GIDs {
		groups = append(groups, strconv.FormatUint(uint64(g), 10))
	}
	if id.Partial {
		if more, err := userGroups(uid); err == nil {
			groups = append(groups, more...)
		}
	}
	for _, ent := range a.entries {
		switch ent.kind {
		case "gid":
			if slices.Contains(groups, strconv.FormatUint(uint64(ent.id), 10)) {
				return true
			}
		case "group":
			if g, err := lookupGroup(ent.name); err == nil && slices.Contains(groups, g) {
				return true
			}
		case "uid":
			if ent.id == id.UID {
				return true
			}
		case "user":
			if u, err := lookupUser(ent.name); err == nil && u == uid {
				return true
			}
		}
	}
	return false
}
