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
	lookupUser  = func(name string) (string, error) { u, e := user.Lookup(name); return uidOf(u, e) }
	lookupGroup = func(name string) (string, error) {
		g, e := user.LookupGroup(name)
		if e != nil {
			return "", e
		}
		return g.Gid, nil
	}
	userGroups = func(uid string) ([]string, error) {
		u, e := user.LookupId(uid)
		if e != nil {
			return nil, e
		}
		return u.GroupIds()
	}
)

func uidOf(u *user.User, e error) (string, error) {
	if e != nil {
		return "", e
	}
	return u.Uid, nil
}

// ParseAllow validates list. Every named user and group must exist now;
// names are looked up again at each check, so later changes to the user
// and group databases apply without a restart.
func ParseAllow(list []string) (Allow, error) {
	var a Allow
	for _, s := range list {
		if s == "*" {
			if len(list) != 1 {
				return Allow{}, fmt.Errorf(`"*" must be the only entry`)
			}
			a.all = true
			continue
		}
		kind, value, ok := strings.Cut(s, ":")
		if !ok || value == "" || strings.ContainsAny(value, ": \t\r\n\x00") {
			return Allow{}, fmt.Errorf("invalid entry %q: want user:NAME, group:NAME, uid:N, gid:N or *", s)
		}
		ent := entry{kind: kind}
		switch kind {
		case "user", "group":
			lookup := lookupUser
			if kind == "group" {
				lookup = lookupGroup
			}
			if _, e := lookup(value); e != nil {
				return Allow{}, fmt.Errorf("entry %q: %w", s, e)
			}
			ent.name = value
		case "uid", "gid":
			n, e := strconv.ParseUint(value, 10, 32)
			if e != nil {
				return Allow{}, fmt.Errorf("entry %q: not a number", s)
			}
			ent.id = uint32(n)
		default:
			return Allow{}, fmt.Errorf("invalid entry %q: want user:NAME, group:NAME, uid:N, gid:N or *", s)
		}
		a.entries = append(a.entries, ent)
	}
	return a, nil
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
		if more, e := userGroups(uid); e == nil {
			groups = append(groups, more...)
		}
	}
	for _, ent := range a.entries {
		switch ent.kind {
		case "uid":
			if ent.id == id.UID {
				return true
			}
		case "gid":
			if slices.Contains(groups, strconv.FormatUint(uint64(ent.id), 10)) {
				return true
			}
		case "user":
			if u, e := lookupUser(ent.name); e == nil && u == uid {
				return true
			}
		case "group":
			if g, e := lookupGroup(ent.name); e == nil && slices.Contains(groups, g) {
				return true
			}
		}
	}
	return false
}
