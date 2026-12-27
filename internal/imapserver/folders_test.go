package imapserver

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mohamedboukari/bunmail-mailbox/internal/bunmail"
	"github.com/mohamedboukari/bunmail-mailbox/internal/db"
	"github.com/mohamedboukari/bunmail-mailbox/internal/db/dbtest"
	"github.com/mohamedboukari/bunmail-mailbox/internal/mailboxes"
	"github.com/mohamedboukari/bunmail-mailbox/internal/messages"
	"github.com/mohamedboukari/bunmail-mailbox/internal/users"
	"github.com/mohamedboukari/bunmail-mailbox/migrations"
)

// talk logs in and returns a function that sends a command and returns every
// line of the answer. The last one starts with "a OK", "a NO" or "a BAD".
func talk(t *testing.T, address, user, password string) func(command string) []string {
	t.Helper()
	conn, err := tls.Dial("tcp", address, testTLS)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	lines := bufio.NewReader(conn)
	lines.ReadString('\n')
	send := func(command string) (answer []string) {
		io.WriteString(conn, "a "+command+"\r\n")
		for {
			line, err := lines.ReadString('\n')
			if err != nil {
				t.Fatalf("%s: the connection ended after %q", command, answer)
			}
			// A line of a message may end in another way, which stays visible.
			answer = append(answer, strings.TrimSuffix(line, "\r\n"))
			if strings.HasPrefix(line, "a ") {
				return answer
			}
		}
	}
	if answer := send("LOGIN " + user + " " + password); !strings.HasPrefix(answer[0], "a OK") {
		t.Fatalf("LOGIN = %q", answer)
	}
	return send
}

// testMail is a server with a real database and real files.
type testMail struct {
	*testServer
	pool     *pgxpool.Pool
	address  string
	messages *messages.Service
	// files is where the raw messages are.
	files string
	// alice and bob send a command over a connection of that user.
	alice, bob func(command string) []string
	// aliceID and bobID are their users.
	aliceID, bobID int64
	// passwords holds the app password of each address.
	passwords map[string]string
}

// noKeys stands for BunMail, which sending is the business of.
type noKeys struct{}

func (noKeys) CreateSendingKey(_ context.Context, _, address string) (bunmail.SendingKey, bunmail.Secret, error) {
	return bunmail.SendingKey{ID: "key_" + address}, "", nil
}

func (noKeys) RevokeSendingKey(context.Context, string) error { return nil }

// startMail serves two users. Alice has four messages and some folders of her
// own, Bob has one message and the folder Secret. The files of these messages
// are missing.
func startMail(t *testing.T) *testMail {
	t.Helper()
	pool, err := db.Open(t.Context(), dbtest.NewDatabase(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(t.Context(), pool, migrations.Files, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	folders := mailboxes.NewService(mailboxes.NewStore(pool))
	accounts := users.NewService(users.NewStore(pool), folders, noKeys{})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	mail := &testMail{pool: pool, address: listener.Addr().String(), files: t.TempDir(), passwords: map[string]string{}}
	blobs, err := messages.NewDiskBlobs(mail.files)
	if err != nil {
		t.Fatalf("open blobs: %v", err)
	}
	mail.messages = messages.NewService(messages.NewStore(pool), blobs)
	mail.testServer = startWith(t, Services{Accounts: accounts, Folders: folders, Messages: mail.messages}, listener, 10)

	logIn := func(address string) func(string) []string {
		if _, err := accounts.Create(t.Context(), address); err != nil {
			t.Fatalf("create %s: %v", address, err)
		}
		credentials, err := accounts.AddAppPassword(t.Context(), address, "test")
		if err != nil {
			t.Fatalf("add app password: %v", err)
		}
		mail.passwords[address] = credentials.AppPassword.Reveal()
		return talk(t, mail.address, address, mail.passwords[address])
	}
	mail.alice, mail.bob = logIn("alice@example.com"), logIn("bob@example.com")
	for _, statement := range []string{
		`UPDATE mailboxes SET uid_validity = 77, next_uid = 9`,
		`INSERT INTO mailboxes (user_id, name, uid_validity)
			SELECT id, name, 78 FROM users, unnest(ARRAY['Projects', 'Projects/2026', 'Entwürfe']) AS name WHERE address LIKE 'alice%'`,
		`INSERT INTO mailboxes (user_id, name, uid_validity) SELECT id, 'Secret', 78 FROM users WHERE address LIKE 'bob%'`,
		`INSERT INTO message_blobs (sha256, size, storage_key) VALUES (sha256('x'), 100, 'x')`,
		`INSERT INTO messages (user_id, mailbox_id, uid, blob_id, size, internal_date, modseq, flags)
			SELECT b.user_id, b.id, m.uid, sha256('x'), 100, now(), 1, m.flags
			FROM mailboxes b JOIN users u ON u.id = b.user_id,
				(VALUES (1, '{"\\Seen"}'::text[]), (2, '{}'), (5, '{"\\Seen","\\Deleted"}'), (8, '{}')) AS m (uid, flags)
			WHERE b.name = 'INBOX' AND (u.address LIKE 'alice%' OR m.uid = 1)`,
	} {
		if _, err := pool.Exec(t.Context(), statement); err != nil {
			t.Fatalf("insert mail: %v", err)
		}
	}
	const ids = "SELECT min(id) FILTER (WHERE address LIKE 'alice%'), min(id) FILTER (WHERE address LIKE 'bob%') FROM users"
	if err := pool.QueryRow(t.Context(), ids).Scan(&mail.aliceID, &mail.bobID); err != nil {
		t.Fatalf("read users: %v", err)
	}
	return mail
}

func TestFolders(t *testing.T) {
	t.Parallel()

	mail := startMail(t)
	const (
		noMailbox  = "a NO [NONEXISTENT] No such mailbox"
		readOnly   = "a NO [CANNOT] The mailbox was opened read-only"
		changeable = `\Answered \Flagged \Deleted \Seen \Draft \*`
		status     = "(MESSAGES RECENT UIDNEXT UIDVALIDITY UNSEEN DELETED SIZE DELETED-STORAGE)"
	)
	selected := func(messages, next, validity, permanent string) []string {
		return []string{
			"* " + messages + " EXISTS",
			"* 0 RECENT",
			"* OK [UIDVALIDITY " + validity + "] UIDs valid",
			"* OK [UIDNEXT " + next + "] Predicted next UID",
			`* FLAGS (\Answered \Flagged \Deleted \Seen \Draft)`,
			"* OK [PERMANENTFLAGS (" + permanent + ")] Permanent flags",
		}
	}
	tests := []struct {
		as      string
		command string
		want    []string
	}{
		{"alice", `LIST "" *`, []string{
			`* LIST (\HasNoChildren) "/" INBOX`,
			`* LIST (\HasNoChildren \Archive) "/" "Archive"`,
			`* LIST (\HasNoChildren \Drafts) "/" "Drafts"`,
			`* LIST (\HasNoChildren) "/" "Entw&APw-rfe"`,
			`* LIST (\HasNoChildren \Junk) "/" "Junk"`,
			`* LIST (\HasChildren) "/" "Projects"`,
			`* LIST (\HasNoChildren) "/" "Projects/2026"`,
			`* LIST (\HasNoChildren \Sent) "/" "Sent"`,
			`* LIST (\HasNoChildren \Trash) "/" "Trash"`,
			"a OK LIST completed",
		}},
		{"alice", `LIST "" P%`, []string{`* LIST (\HasChildren) "/" "Projects"`, "a OK LIST completed"}},
		{"alice", `LIST Projects/ %`, []string{`* LIST (\HasNoChildren) "/" "Projects/2026"`, "a OK LIST completed"}},
		{"alice", `LIST "" inbox`, []string{`* LIST (\HasNoChildren) "/" INBOX`, "a OK LIST completed"}},
		{"alice", `LIST "" sent`, []string{"a OK LIST completed"}},
		{"alice", `LIST "" ""`, []string{`* LIST (\Noselect) "/" ""`, "a OK LIST completed"}},
		{"alice", `LIST "" (J* T*)`, []string{
			`* LIST (\HasNoChildren \Junk) "/" "Junk"`, `* LIST (\HasNoChildren \Trash) "/" "Trash"`, "a OK LIST completed",
		}},
		{"alice", `LIST (SPECIAL-USE) "" % RETURN (SPECIAL-USE SUBSCRIBED)`, []string{
			`* LIST (\HasNoChildren \Archive \Subscribed) "/" "Archive"`,
			`* LIST (\HasNoChildren \Drafts \Subscribed) "/" "Drafts"`,
			`* LIST (\HasNoChildren \Junk \Subscribed) "/" "Junk"`,
			`* LIST (\HasNoChildren \Sent \Subscribed) "/" "Sent"`,
			`* LIST (\HasNoChildren \Trash \Subscribed) "/" "Trash"`,
			"a OK LIST completed",
		}},
		{"alice", `LSUB "" S*`, []string{`* LSUB (\HasNoChildren \Sent \Subscribed) "/" "Sent"`, "a OK LSUB completed"}},
		{"alice", `LIST "" "` + strings.Repeat("*", maxPatternLength) + `x"`, []string{"a NO [LIMIT] The pattern is too long"}},
		{"alice", `LIST "` + strings.Repeat("x", maxPatternLength) + `" (a b)`, []string{"a NO [LIMIT] The pattern is too long"}},

		{"alice", "STATUS inbox " + status, []string{
			"* STATUS INBOX (MESSAGES 4 UIDNEXT 9 UIDVALIDITY 77 UNSEEN 2 DELETED 1 SIZE 400 DELETED-STORAGE 100 RECENT 0)",
			"a OK STATUS completed",
		}},
		{"alice", "STATUS Projects/2026 (MESSAGES UIDNEXT)", []string{`* STATUS "Projects/2026" (MESSAGES 0 UIDNEXT 1)`, "a OK STATUS completed"}},
		{"alice", "STATUS Nothing (MESSAGES)", []string{noMailbox}},

		{"alice", "SUBSCRIBE Sent", []string{"a OK SUBSCRIBE completed"}},
		{"alice", "SUBSCRIBE Nothing", []string{noMailbox}},
		{"alice", "UNSUBSCRIBE Sent", []string{"a NO [CANNOT] Every mailbox is always subscribed"}},
		{"alice", "UNSUBSCRIBE Nothing", []string{noMailbox}},

		{"alice", "SELECT INBOX", append(selected("4", "9", "77", changeable), "a OK [READ-WRITE] SELECT completed")},
		{"alice", "EXPUNGE", []string{"* 3 EXPUNGE", "a OK EXPUNGE completed"}},
		{"alice", "EXAMINE Entw&APw-rfe", append(append([]string{"* OK [CLOSED] Previous mailbox is now closed"}, selected("0", "1", "78", "")...), "a OK [READ-ONLY] EXAMINE completed")},
		{"alice", "EXPUNGE", []string{readOnly}},
		{"alice", "CLOSE", []string{"a OK CLOSE completed"}},
		{"alice", "SELECT INBOX", append(selected("3", "9", "77", changeable), "a OK [READ-WRITE] SELECT completed")},
		{"alice", "CLOSE", []string{"a OK CLOSE completed"}},
		{"alice", "SELECT INBOX", append(selected("3", "9", "77", changeable), "a OK [READ-WRITE] SELECT completed")},
		{"alice", "UNSELECT", []string{"a OK UNSELECT completed"}},
		{"alice", "SELECT Nothing", []string{noMailbox}},

		// Bob's folders. The answer is the same as for one that does not exist.
		{"alice", `LIST "" Secret`, []string{"a OK LIST completed"}},
		{"alice", `LSUB "" Secret`, []string{"a OK LSUB completed"}},
		{"alice", "STATUS Secret (MESSAGES)", []string{noMailbox}},
		{"alice", "SELECT Secret", []string{noMailbox}},
		{"alice", "EXAMINE Secret", []string{noMailbox}},
		{"alice", "SUBSCRIBE Secret", []string{noMailbox}},
		{"alice", "UNSUBSCRIBE Secret", []string{noMailbox}},
		{"bob", `LIST "" (Projects* Secret)`, []string{`* LIST (\HasNoChildren) "/" "Secret"`, "a OK LIST completed"}},
		{"bob", "STATUS INBOX (MESSAGES UNSEEN)", []string{"* STATUS INBOX (MESSAGES 1 UNSEEN 0)", "a OK STATUS completed"}},
		{"bob", "SELECT Projects", []string{noMailbox}},
	}
	for _, tt := range tests {
		send := mail.alice
		if tt.as == "bob" {
			send = mail.bob
		}
		if got := send(tt.command); !slices.Equal(got, tt.want) {
			t.Errorf("%s: %.60s\n got %q\nwant %q", tt.as, tt.command, got, tt.want)
		}
	}

	if got := mail.alice("CAPABILITY")[0]; !strings.Contains(got, " SPECIAL-USE") || !strings.Contains(got, " CHILDREN") {
		t.Errorf("CAPABILITY = %q", got)
	}
	mail.noProblems(t)
}

func TestFoldersWithoutADatabase(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := startWith(t, Services{Accounts: &fakeAccounts{}, Folders: &fakeFolders{down: errors.New("database is down")}}, listener, 10)
	send := talk(t, listener.Addr().String(), testAddress, testPassword)
	commands := map[string]string{
		"LIST": `LIST "" *`, "STATUS": "STATUS Private (MESSAGES)", "SELECT": "SELECT Private",
		"SUBSCRIBE": "SUBSCRIBE Private", "UNSUBSCRIBE": "UNSUBSCRIBE Private",
	}
	for name, command := range commands {
		if got := send(command); len(got) != 1 || !strings.HasPrefix(got[0], "a NO [UNAVAILABLE]") {
			t.Errorf("%s = %q, want UNAVAILABLE", command, got)
		}
		if want := `"level":"ERROR","msg":"imap command failed"`; !strings.Contains(server.logs.String(), `"command":"`+name+`","user_id":7`) || !strings.Contains(server.logs.String(), want) {
			t.Errorf("%s was not logged: %s", name, server.logs)
		}
	}
	// Names of folders are private too.
	if strings.Contains(server.logs.String(), "Private") {
		t.Errorf("the log contains the name of a folder: %s", server.logs)
	}
}

func TestMatches(t *testing.T) {
	t.Parallel()

	tests := []struct {
		pattern, name string
		want          bool
	}{
		{"", "", true},
		{"", "a", false},
		{"a", "", false},
		{"Sent", "Sent", true},
		{"Sent", "sent", false},
		{"Sen", "Sent", false},
		{"Sent", "Sen", false},
		{"*", "a/b/c", true},
		{"%", "a", true},
		{"%", "a/b", false},
		{"%", "", true},
		{"%/%", "a/b", true},
		{"%/%", "a/b/c", false},
		{"%/*", "a/b/c", true},
		{"a%", "a/b", false},
		{"a*c", "a/b/c", true},
		{"a*c", "a/b/cd", false},
		{"*b*", "a/b/c", true},
		{"a%%c", "abc", true},
		{"*%", "a/b", true},
		{"%b", "a/b", false},
		{"%b", "aab", true},
	}
	for _, tt := range tests {
		if got := matches(tt.pattern, tt.name); got != tt.want {
			t.Errorf("matches(%q, %q) = %v, want %v", tt.pattern, tt.name, got, tt.want)
		}
	}

	begin := time.Now()
	matches(strings.Repeat("*a", maxPatternLength/2)+"b", strings.Repeat("a", 250))
	if took := time.Since(begin); took > time.Second {
		t.Errorf("a long pattern took %v", took)
	}
}
