package engine

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"junkcloud/internal/crypt"
	"junkcloud/internal/store"
)

// Puste pliki, kopie i porzucone wysyłki nie zajmują dysku, ale rosną w bazie.
func TestFriendCannotFloodDatabase(t *testing.T) {
	a, b, c := maxFriendVersions, maxFriendUploads, rowsFor
	defer func() { maxFriendVersions, maxFriendUploads, rowsFor = a, b, c }()
	maxFriendVersions, maxFriendUploads, rowsFor = 5, 3, 0
	s, err := store.Open(filepath.Join(t.TempDir(), "db"), crypt.ID())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	e := New(s, nil, crypt.Random(32))
	s.OnChange = e.Changed
	for _, o := range []string{"jan", "admin"} {
		role := store.Friend
		if o == "admin" {
			role = "admin"
		}
		s.Put(store.Write{Kind: store.KUser, Key: o, Doc: store.User{Name: o, Role: role}},
			store.Write{Kind: store.KBucket, Key: o + "-x", Doc: store.Bucket{Name: o + "-x", Owner: o}})
	}
	put := func(o string) error {
		_, err := e.Commit(&store.Version{Bucket: o + "-x", Key: "ten-sam"}, nil)
		return err
	}
	for range 5 {
		if err := put("jan"); err != nil {
			t.Fatal(err)
		}
	}
	if err := put("jan"); !errors.Is(err, ErrLimit) {
		t.Fatal(err)
	}
	for range 7 {
		if err := put("admin"); err != nil {
			t.Fatal(err)
		}
	}
	maxFriendVersions = 100
	if err := put("jan"); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		s.DB.Exec(`INSERT INTO uploads VALUES(?,?,?,?,?)`, i, "jan-x", "k", time.Now().UnixMilli(), []byte("{}"))
	}
	bk, _ := e.Bucket("jan-x")
	if n, err := e.FriendRoom(bk); n != 0 || err != nil {
		t.Fatal(n, err)
	}
}
