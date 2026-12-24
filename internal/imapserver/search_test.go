package imapserver

import (
	"strings"
	"testing"
	"time"
)

func TestSearch(t *testing.T) {
	t.Parallel()

	mail := startMail(t)
	// Late in the evening west of Greenwich is the next day in UTC.
	mail.receive(t, "inb_1", "four", time.Date(2026, 3, 9, 23, 30, 0, 0, time.FixedZone("", -3600)), mail.aliceID)
	mail.receive(t, "inb_2", "seven77", time.Date(2026, 3, 11, 0, 0, 0, 0, time.UTC), mail.aliceID)
	for _, statement := range []string{
		"UPDATE messages SET internal_date = '2020-01-01T12:00:00Z' WHERE uid < 9",
		"UPDATE messages SET flags = '{Work}' WHERE uid = 9",
	} {
		if _, err := mail.pool.Exec(t.Context(), statement); err != nil {
			t.Fatalf("update: %v", err)
		}
	}
	mail.alice("SELECT INBOX")

	// Number: UID and flags. 1: 1 seen. 2: 2. 3: 5 seen, deleted. 4: 8.
	// 5: 9 Work, 10 March. 6: 10, 11 March.
	for criteria, want := range map[string]string{
		"ALL":                           " 1 2 3 4 5 6",
		"2:3,9":                         " 2 3",
		"*":                             " 6",
		"100:*":                         " 6",
		"UID 5:9":                       " 3 4 5",
		"UID 100:*":                     " 6",
		"2:5 UID 5:*":                   " 3 4 5",
		"NOT 2:5":                       " 1 6",
		"SEEN":                          " 1 3",
		"UNSEEN":                        " 2 4 5 6",
		"SEEN UNDELETED":                " 1",
		"SEEN DELETED":                  " 3",
		"KEYWORD work":                  " 5",
		"UNKEYWORD WORK":                " 1 2 3 4 6",
		"RECENT":                        "",
		"OLD":                           " 1 2 3 4 5 6",
		"SINCE 10-Mar-2026":             " 5 6",
		"SINCE 11-Mar-2026":             " 6",
		"BEFORE 10-Mar-2026":            " 1 2 3 4",
		"BEFORE 11-Mar-2026":            " 1 2 3 4 5",
		"ON 10-Mar-2026":                " 5",
		"ON 11-Mar-2026":                " 6",
		"LARGER 7":                      " 1 2 3 4",
		"LARGER 6 SMALLER 100":          " 6",
		"SMALLER 7":                     " 5",
		"OR SEEN 6":                     " 1 3 6",
		"OR 1 2":                        " 1 2",
		"OR (SEEN DELETED) (UID 10)":    " 3 6",
		"NOT (SEEN DELETED)":            " 1 2 4 5 6",
		"NOT SEEN NOT UID 10":           " 2 4 5",
		"OR NOT UID 2:10 NOT SMALLER 7": " 1 2 3 4 6",
	} {
		check(t, mail.alice, []exchange{{"SEARCH " + criteria, []string{"* SEARCH" + want, searched}}})
	}

	const noText = "a NO [CANNOT] Searching in the text of messages is not available yet"
	check(t, mail.alice, []exchange{
		{"UID SEARCH SEEN", []string{"* SEARCH 1 5", uidSearched}},
		{"SEARCH RETURN () SEEN", []string{`* ESEARCH (TAG "a") ALL 1,3`, searched}},
		{"UID SEARCH RETURN (MIN MAX COUNT ALL) UID 5:*", []string{`* ESEARCH (TAG "a") UID ALL 5,8:10 MIN 5 MAX 10 COUNT 4`, uidSearched}},
		{"SEARCH RETURN (COUNT) RECENT", []string{`* ESEARCH (TAG "a") COUNT 0`, searched}},
		{"SEARCH RETURN (SAVE) ALL", []string{refused}},
		{"SEARCH UID $", []string{noText}},

		{"SEARCH TEXT hello", []string{noText}},
		{"SEARCH BODY hello", []string{noText}},
		{"SEARCH SUBJECT hello", []string{noText}},
		{"SEARCH SENTSINCE 1-Jan-2026", []string{noText}},
		{"SEARCH SENTBEFORE 1-Jan-2026", []string{noText}},
		{"SEARCH NOT TEXT hello", []string{noText}},
		{"SEARCH OR SEEN FROM hello", []string{noText}},
		{"SEARCH OR FROM hello SEEN", []string{noText}},

		{"SELECT Projects", []string{
			"* OK [CLOSED] Previous mailbox is now closed", "* 0 EXISTS", "* 0 RECENT", "* OK [UIDVALIDITY 78] UIDs valid", "* OK [UIDNEXT 1] Predicted next UID",
			`* FLAGS (\Answered \Flagged \Deleted \Seen \Draft)`, `* OK [PERMANENTFLAGS (\Answered \Flagged \Deleted \Seen \Draft \*)] Permanent flags`, "a OK [READ-WRITE] SELECT completed",
		}},
		{"SEARCH ALL", []string{"* SEARCH", searched}},
		{"UID SEARCH *", []string{"* SEARCH", uidSearched}},
		{"FETCH 1:* UID", []string{fetched}},
	})
	mail.noProblems(t)
	if strings.Contains(mail.logs.String(), "hello") {
		t.Error("the log contains what was searched for")
	}
}
