package imapserver

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/emersion/go-imap/v2"
	goimap "github.com/emersion/go-imap/v2/imapserver"

	"github.com/mohamedboukari/bunmail-mailbox/internal/mailboxes"
)

// maxPatternLength limits the patterns of one LIST, because matching them
// takes time for each folder.
const maxPatternLength = 1000

// openFolder is the folder a client has selected.
type openFolder struct {
	id int64
	// uids are the messages the client knows about, in ascending order. The
	// place in this list is the sequence number, which must not change behind
	// the client's back.
	uids []uint32
	// modseq is the MODSEQ up to which the client knows all changes.
	modseq int64
	// readOnly is set by EXAMINE. The library passes on the commands that
	// change something all the same, so each of them has to look at it.
	readOnly bool
}

// count returns the number of messages, which fits: a UID is 32 bits too.
func (f *openFolder) count() uint32 {
	return uint32(len(f.uids)) //nolint:gosec // See above.
}

// number returns the sequence number of a message that the client knows.
func (f *openFolder) number(uid uint32) uint32 {
	place, _ := slices.BinarySearch(f.uids, uid)
	return uint32(place) + 1 //nolint:gosec // See count.
}

var (
	errNoMailbox = &imap.Error{
		Type: imap.StatusResponseTypeNo,
		Code: imap.ResponseCodeNonExistent,
		Text: "No such mailbox",
	}
	errPatternTooLong = &imap.Error{
		Type: imap.StatusResponseTypeNo,
		Code: imap.ResponseCodeLimit,
		Text: "The pattern is too long",
	}
	errAlwaysSubscribed = &imap.Error{
		Type: imap.StatusResponseTypeNo,
		Code: imap.ResponseCodeCannot,
		Text: "Every mailbox is always subscribed",
	}
	errReadOnly = &imap.Error{
		Type: imap.StatusResponseTypeNo,
		Code: imap.ResponseCodeCannot,
		Text: "The mailbox was opened read-only",
	}
)

// systemFlags are the flags every message can have.
var systemFlags = []imap.Flag{imap.FlagAnswered, imap.FlagFlagged, imap.FlagDeleted, imap.FlagSeen, imap.FlagDraft}

// List answers LIST and LSUB. Every folder counts as subscribed, so LSUB shows
// them all.
func (s *session) List(w *goimap.ListWriter, reference string, patterns []string, options *imap.ListOptions) error {
	if len(patterns) == 0 {
		// An empty pattern asks for the delimiter only.
		return w.WriteList(&imap.ListData{Attrs: []imap.MailboxAttr{imap.MailboxAttrNoSelect}, Delim: mailboxes.Delimiter})
	}
	length := 0
	for i := range patterns {
		patterns[i] = reference + patterns[i]
		length += len(patterns[i])
	}
	if length > maxPatternLength {
		return errPatternTooLong
	}

	ctx, cancel := s.command()
	defer cancel()
	folders, err := s.server.services.Folders.List(ctx, s.login.UserID)
	if err != nil {
		return s.failed(ctx, "LIST", err)
	}
	for _, folder := range folders {
		if options.SelectSpecialUse && folder.SpecialUse == "" || !matchesAny(patterns, folder.Name) {
			continue
		}
		attrs := []imap.MailboxAttr{childrenAttr(folders, folder.Name)}
		// Also without being asked: many mail apps never ask for it, and make
		// a second Sent folder when they are not told which one it is.
		if folder.SpecialUse != "" {
			attrs = append(attrs, imap.MailboxAttr(folder.SpecialUse))
		}
		if options.SelectSubscribed || options.ReturnSubscribed {
			attrs = append(attrs, imap.MailboxAttrSubscribed)
		}
		if err := w.WriteList(&imap.ListData{Attrs: attrs, Delim: mailboxes.Delimiter, Mailbox: folder.Name}); err != nil {
			return err
		}
	}
	return nil
}

// childrenAttr tells whether there are folders below name.
func childrenAttr(folders []mailboxes.Mailbox, name string) imap.MailboxAttr {
	for _, folder := range folders {
		if strings.HasPrefix(folder.Name, name+string(mailboxes.Delimiter)) {
			return imap.MailboxAttrHasChildren
		}
	}
	return imap.MailboxAttrHasNoChildren
}

// Status answers STATUS, which looks at a folder without opening it.
func (s *session) Status(name string, _ *imap.StatusOptions) (*imap.StatusData, error) {
	status, err := s.status("STATUS", name)
	if err != nil {
		return nil, err
	}
	// The library writes what the client asked for. No message is "recent":
	// that flag is obsolete, and would mean keeping track of each session.
	return &imap.StatusData{
		Mailbox:        status.Name,
		NumMessages:    &status.Messages,
		NumRecent:      new(uint32),
		UIDNext:        imap.UID(status.UIDNext),
		UIDValidity:    status.UIDValidity,
		NumUnseen:      &status.Unseen,
		NumDeleted:     &status.Deleted,
		Size:           &status.Size,
		DeletedStorage: &status.DeletedSize,
	}, nil
}

// Select opens a folder, for SELECT and for EXAMINE. The library has closed
// the previous one.
func (s *session) Select(name string, options *imap.SelectOptions) (*imap.SelectData, error) {
	status, err := s.status("SELECT", name)
	if err != nil {
		return nil, err
	}
	ctx, cancel := s.command()
	defer cancel()
	uids, err := s.server.services.Messages.UIDs(ctx, s.login.UserID, status.ID)
	if err != nil {
		return nil, s.failed(ctx, "SELECT", err)
	}
	// A message that arrived since the status would be higher than UIDNEXT,
	// which cannot be. Poll reports it after the next command.
	known, _ := slices.BinarySearch(uids, status.UIDNext)
	s.open = &openFolder{id: status.ID, uids: uids[:known], modseq: status.ModSeq, readOnly: options.ReadOnly}
	permanent := append(slices.Clone(systemFlags), imap.FlagWildcard) // Any keyword.
	if options.ReadOnly {
		permanent = nil
	}
	return &imap.SelectData{
		Flags:          systemFlags,
		PermanentFlags: permanent,
		NumMessages:    s.open.count(),
		UIDNext:        imap.UID(status.UIDNext),
		UIDValidity:    status.UIDValidity,
	}, nil
}

// Unselect closes the folder.
func (s *session) Unselect() error {
	s.open = nil
	return nil
}

// Expunge answers EXPUNGE, and is also called by CLOSE. It does not
// remove anything yet, which is the second half of #10.
func (s *session) Expunge(*goimap.ExpungeWriter, *imap.UIDSet) error {
	if s.open.readOnly {
		return errReadOnly
	}
	return nil
}

// Subscribe accepts every folder that exists, because it already is.
func (s *session) Subscribe(name string) error {
	_, err := s.status("SUBSCRIBE", name)
	return err
}

// Unsubscribe is refused: a folder that is hidden in one mail app would be gone
// from all of them.
func (s *session) Unsubscribe(name string) error {
	if _, err := s.status("UNSUBSCRIBE", name); err != nil {
		return err
	}
	return errAlwaysSubscribed
}

// status looks up a folder of the user who is logged in.
func (s *session) status(command, name string) (mailboxes.Status, error) {
	ctx, cancel := s.command()
	defer cancel()
	status, err := s.server.services.Folders.Status(ctx, s.login.UserID, name)
	if errors.Is(err, mailboxes.ErrNoMailbox) {
		return mailboxes.Status{}, errNoMailbox
	}
	if err != nil {
		return mailboxes.Status{}, s.failed(ctx, command, err)
	}
	return status, nil
}

// failed logs why a command could not be answered, and returns the answer.
func (s *session) failed(ctx context.Context, command string, err error) error {
	if s.ctx.Err() == nil {
		s.logger.ErrorContext(ctx, "imap command failed", "command", command, "user_id", s.login.UserID, "error", err)
	}
	return errTryLater
}

// matchesAny reports whether one of the patterns matches the folder. INBOX is
// the one name that is the same in capitals or not.
func matchesAny(patterns []string, name string) bool {
	for _, pattern := range patterns {
		if name == "INBOX" {
			pattern = strings.ToUpper(pattern)
		}
		if matches(pattern, name) {
			return true
		}
	}
	return false
}

// matches reports whether the pattern of a LIST matches the whole name: * is
// any text and % is any text within one level.
//
// The library has a function for this, but it gets slow with many wildcards.
// Here the time is at most the length of the pattern times that of the name.
func matches(pattern, name string) bool {
	// reached[i] tells whether the pattern so far matches the first i bytes.
	reached := make([]bool, len(name)+1)
	reached[0] = true
	for _, char := range []byte(pattern) {
		if char == '*' || char == '%' {
			for i := range len(name) {
				if reached[i] && (char == '*' || name[i] != mailboxes.Delimiter) {
					reached[i+1] = true
				}
			}
			continue
		}
		for i := len(name); i > 0; i-- {
			reached[i] = reached[i-1] && name[i-1] == char
		}
		reached[0] = false
	}
	return reached[len(name)]
}
