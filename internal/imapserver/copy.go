package imapserver

import (
	"context"
	"errors"

	"github.com/emersion/go-imap/v2"
	goimap "github.com/emersion/go-imap/v2/imapserver"

	"github.com/mohamedboukari/bunmail-mailbox/internal/mailboxes"
	"github.com/mohamedboukari/bunmail-mailbox/internal/messages"
)

// errTryCreate answers a command with a target folder that does not exist. The
// code tells the client that it could create it first.
var errTryCreate = &imap.Error{
	Type: imap.StatusResponseTypeNo,
	Code: imap.ResponseCodeTryCreate,
	Text: "No such mailbox",
}

// target looks up the folder that a command puts messages in.
func (s *session) target(command, name string) (mailboxes.Status, error) {
	folder, err := s.status(command, name)
	if errors.Is(err, errNoMailbox) {
		return folder, errTryCreate
	}
	return folder, err
}

// Copy answers COPY and UID COPY.
func (s *session) Copy(set imap.NumSet, name string) (*imap.CopyData, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	data, _, err := s.transfer("COPY", s.server.services.Messages.Copy, set, name)
	return data, err
}

// Move answers MOVE and UID MOVE. Mail apps use it to delete and to archive.
func (s *session) Move(w *goimap.MoveWriter, set imap.NumSet, name string) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if s.open.readOnly {
		return errReadOnly
	}
	data, moved, err := s.transfer("MOVE", s.server.services.Messages.Move, set, name)
	if err != nil || data == nil {
		return err
	}
	if err := w.WriteCopyData(data); err != nil {
		return err
	}
	return s.open.remove(moved, w.WriteExpunge)
}

// transfer copies or moves messages of the open folder. It returns no data
// when none of them exists.
func (s *session) transfer(
	command string,
	run func(ctx context.Context, userID, source, target int64, uids []uint32) (messages.Copied, error),
	set imap.NumSet,
	name string,
) (data *imap.CopyData, source []uint32, err error) {
	if imap.IsSearchRes(set) {
		return nil, nil, errNotAvailable
	}
	folder, err := s.target(command, name)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := s.command()
	defer cancel()
	copied, err := run(ctx, s.login.UserID, s.open.id, folder.ID, s.open.in(set))
	if err != nil {
		return nil, nil, s.failed(ctx, command, err)
	}
	if len(copied.Source) == 0 {
		return nil, nil, nil
	}
	s.logger.InfoContext(ctx, "imap messages transferred", "command", command, "user_id", s.login.UserID, "mailbox_id", s.open.id, "target_id", folder.ID, "count", len(copied.Source))
	return &imap.CopyData{
		UIDValidity: folder.UIDValidity,
		SourceUIDs:  uidSet(copied.Source),
		DestUIDs:    uidSet(copied.Target),
	}, copied.Source, nil
}

// uidSet returns ascending UIDs as a set.
func uidSet(uids []uint32) imap.UIDSet {
	var set imap.UIDSet
	for _, uid := range uids {
		set.AddNum(imap.UID(uid))
	}
	return set
}
