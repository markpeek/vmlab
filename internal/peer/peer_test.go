package peer

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestFromConnReportsTheConnectingProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	client, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	server, err := listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Close() }()
	id, err := FromConn(server)
	if err != nil {
		t.Fatal(err)
	}
	if id.UID != uint32(os.Geteuid()) {
		t.Fatalf("uid %d, want %d", id.UID, os.Geteuid())
	}
	if len(id.GIDs) == 0 || id.GIDs[0] != uint32(os.Getegid()) {
		t.Fatalf("groups %v, want effective group %d first", id.GIDs, os.Getegid())
	}
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range groups {
		if !id.Partial && !slices.Contains(id.GIDs, uint32(g)) {
			t.Fatalf("groups %v miss supplementary group %d", id.GIDs, g)
		}
	}
}

func TestContextCarriesIdentity(t *testing.T) {
	if _, ok := FromContext(context.Background()); ok {
		t.Fatal("empty context has an identity")
	}
	id := Identity{UID: 1001, GIDs: []uint32{1001}}
	got, ok := FromContext(NewContext(context.Background(), id))
	if !ok || got.UID != 1001 {
		t.Fatalf("got %+v, %v", got, ok)
	}
}

// fakeDatabase replaces the user and group lookups for one test.
func fakeDatabase(t *testing.T, users, groups map[string]string, member map[string][]string) {
	t.Helper()
	u, g, m := lookupUser, lookupGroup, userGroups
	t.Cleanup(func() { lookupUser, lookupGroup, userGroups = u, g, m })
	find := func(db map[string]string) func(string) (string, error) {
		return func(name string) (string, error) {
			if id, ok := db[name]; ok {
				return id, nil
			}
			return "", errors.New("unknown " + name)
		}
	}
	lookupUser, lookupGroup = find(users), find(groups)
	userGroups = func(uid string) ([]string, error) { return member[uid], nil }
}

func TestParseAllowRejectsBadEntries(t *testing.T) {
	fakeDatabase(t, map[string]string{"alice": "1001"}, map[string]string{"vmlab-net": "2000"}, nil)
	for _, list := range [][]string{
		{""},
		{" "},
		{"alice"},
		{"user:"},
		{"uid:x"},
		{"uid:-1"},
		{"gid:4294967296"},
		{"host:alice"},
		{"user:al ice"},
		{"*", "user:alice"},
	} {
		if _, err := ParseAllow(list); err == nil {
			t.Errorf("%q accepted", list)
		}
	}
	if _, err := ParseAllow([]string{"user:alice", "group:vmlab-net", "uid:5", "gid:6"}); err != nil {
		t.Fatal(err)
	}
	// Names that don't resolve are accepted, so a removed user or a
	// directory service that isn't up yet can't stop the daemon, and
	// reported.
	a, err := ParseAllow([]string{"user:alice", "user:bob", "group:nope", "uid:7"})
	if err != nil || !slices.Equal(a.Unresolved(), []string{"user:bob", "group:nope"}) || a.Permits(Identity{UID: 1002}) {
		t.Fatal(a.Unresolved(), err)
	}
}

func TestAllowPermits(t *testing.T) {
	fakeDatabase(t,
		map[string]string{"alice": "1001", "bob": "1002"},
		map[string]string{"vmlab-net": "2000"},
		map[string][]string{"1003": {"1003", "2000"}})
	alice := Identity{UID: 1001, GIDs: []uint32{1001}}
	bob := Identity{UID: 1002, GIDs: []uint32{1002, 2000}}
	carol := Identity{UID: 1003, GIDs: []uint32{1003}}
	dave := Identity{UID: 1004, GIDs: []uint32{1004, 3000}}
	root := Identity{UID: 0, GIDs: []uint32{0}}

	empty, _ := ParseAllow(nil)
	if !empty.Empty() || empty.Permits(alice) || !empty.Permits(root) {
		t.Fatal("an empty list must allow only root")
	}
	everyone, _ := ParseAllow([]string{"*"})
	if everyone.Empty() || !everyone.Permits(dave) {
		t.Fatal(`"*" must allow every user`)
	}
	a, err := ParseAllow([]string{"user:alice", "group:vmlab-net", "gid:3000"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		id   Identity
		want bool
	}{
		{"named user", alice, true},
		{"group member", bob, true},
		{"numeric group", dave, true},
		{"not listed", carol, false},
		{"group from the database when the list is partial", Identity{
			UID:     1003,
			GIDs:    []uint32{1003},
			Partial: true,
		}, true},
	} {
		if got := a.Permits(tc.id); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
	byID, _ := ParseAllow([]string{"uid:1003"})
	if !byID.Permits(carol) || byID.Permits(alice) {
		t.Fatal("uid entries must match only that uid")
	}

	// A user removed from the database after the config loaded matches
	// nobody.
	lookupUser = func(string) (string, error) { return "", errors.New("gone") }
	if a.Permits(alice) {
		t.Fatal("a removed user must not be allowed")
	}
}
