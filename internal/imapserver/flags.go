package imapserver

import (
	"errors"
	"slices"

	"github.com/emersion/go-imap/v2"
	goimap "github.com/emersion/go-imap/v2/imapserver"

	"github.com/mohamedboukari/bunmail-mailbox/internal/messages"
)

var (
	errBadFlag = &imap.Error{
		Type: imap.StatusResponseTypeBad,
		Text: "There is no such system flag",
	}
	errFlagLimit = &imap.Error{
		Type: imap.StatusResponseTypeNo,
		Code: imap.ResponseCodeLimit,
		Text: "Too many keywords, or one is too long",
	}
)

// Poll is called after each command. It tells the client what other sessions
// changed, about new messages, and which ones are gone.
//
// The last is not allowed after FETCH, STORE and SEARCH: a client may have sent
// the next command already, with numbers that would then mean other messages.
func (s *session) Poll(w *goimap.UpdateWriter, allowExpunge bool) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return s.look(w, allowExpunge)
}

// look does the work of Poll, also for Idle.
func (s *session) look(w *goimap.UpdateWriter, allowExpunge bool) error {
	if s.open == nil {
		return nil
	}
	ctx, cancel := s.command()
	defer cancel()
	changes, err := s.server.services.Messages.Changes(ctx, s.login.UserID, s.open.id, s.open.modseq)
	if err != nil {
		// The command itself has worked, and an error here would end the
		// connection. The next command looks again.
		_ = s.failed(ctx, "look for changes", err)
		return nil
	}
	if changes.ModSeq != s.open.modseq {
		s.open.modseq = changes.ModSeq
		if err := s.report(w, changes); err != nil {
			return err
		}
	}
	if !s.open.removed || !allowExpunge {
		return nil
	}

	left, err := s.server.services.Messages.UIDs(ctx, s.login.UserID, s.open.id)
	if err != nil {
		_ = s.failed(ctx, "look for removed messages", err)
		return nil
	}
	gone := slices.DeleteFunc(slices.Clone(s.open.uids), func(uid uint32) bool {
		_, found := slices.BinarySearch(left, uid)
		return found
	})
	s.open.removed = false
	return s.open.remove(gone, w.WriteExpunge)
}

// report tells the client about changed flags and new messages, and notes
// whether others are gone.
func (s *session) report(w *goimap.UpdateWriter, changes messages.Changes) error {
	var added []uint32
	for _, message := range changes.Messages {
		if _, known := slices.BinarySearch(s.open.uids, message.UID); !known {
			added = append(added, message.UID)
			continue
		}
		if err := w.WriteMessageFlags(s.open.number(message.UID), imap.UID(message.UID), imapFlags(message.Flags)); err != nil {
			return err
		}
	}
	s.open.uids = append(s.open.uids, added...)
	// Every message of the folder is in the list now, so when the folder has
	// fewer, some were removed.
	if changes.Count != len(s.open.uids) {
		s.open.removed = true
	}
	if len(added) == 0 {
		return nil
	}
	return w.WriteNumMessages(s.open.count())
}

// Store answers STORE and UID STORE. Many messages are changed in steps, so
// that new mail does not wait for all of them. When one step fails, the ones
// before it stay.
func (s *session) Store(w *goimap.FetchWriter, set imap.NumSet, store *imap.StoreFlags, _ *imap.StoreOptions) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if imap.IsSearchRes(set) {
		return errNotAvailable
	}
	if s.open.readOnly {
		return errReadOnly
	}
	change := messages.FlagChange{Op: messages.SetFlags}
	switch store.Op {
	case imap.StoreFlagsAdd:
		change.Op = messages.AddFlags
	case imap.StoreFlagsDel:
		change.Op = messages.RemoveFlags
	case imap.StoreFlagsSet:
	}
	for _, flag := range store.Flags {
		change.Flags = append(change.Flags, string(flag))
	}

	_, withUID := set.(imap.UIDSet)
	for batch := range slices.Chunk(s.open.in(set), batchSize) {
		changed, err := s.changeFlags("STORE", batch, change)
		if err != nil {
			return err
		}
		if store.Silent {
			continue
		}
		for _, message := range changed {
			answer := w.CreateMessage(s.open.number(message.UID))
			if withUID {
				answer.WriteUID(imap.UID(message.UID))
			}
			answer.WriteFlags(imapFlags(message.Flags))
			if err := answer.Close(); err != nil {
				return err
			}
		}
	}
	return nil
}

// changeFlags changes messages of the open folder and returns their flags.
func (s *session) changeFlags(command string, uids []uint32, change messages.FlagChange) ([]messages.MessageFlags, error) {
	ctx, cancel := s.command()
	defer cancel()
	result, err := s.server.services.Messages.ChangeFlags(ctx, s.login.UserID, s.open.id, uids, change)
	switch {
	case errors.Is(err, messages.ErrBadFlag):
		return nil, errBadFlag
	case errors.Is(err, messages.ErrFlagLimit):
		return nil, errFlagLimit
	case err != nil:
		return nil, s.failed(ctx, command, err)
	}
	// The client learns about its own change from the answer. When somebody else
	// was faster, Poll has to report theirs, and then repeats this one.
	if s.open.modseq == result.Before {
		s.open.modseq = result.After
	}
	return result.Messages, nil
}

// marksSeen reports whether a FETCH reads the message on behalf of the user.
// Mail apps use BODY.PEEK for what they load ahead.
func marksSeen(sections []*imap.FetchItemBodySection) bool {
	return slices.ContainsFunc(sections, func(section *imap.FetchItemBodySection) bool { return !section.Peek })
}

// markSeen marks a message as read, and reports whether it was not before. A
// failure is only logged: reading is what the user wants.
func (s *session) markSeen(message *messages.Message) bool {
	if s.open.readOnly || slices.Contains(message.Flags, string(imap.FlagSeen)) {
		return false
	}
	seen := messages.FlagChange{Op: messages.AddFlags, Flags: []string{string(imap.FlagSeen)}}
	changed, err := s.changeFlags("FETCH", []uint32{message.UID}, seen)
	if err != nil || len(changed) == 0 {
		return false
	}
	message.Flags = changed[0].Flags
	return true
}

func imapFlags(flags []string) []imap.Flag {
	list := make([]imap.Flag, len(flags))
	for i, flag := range flags {
		list[i] = imap.Flag(flag)
	}
	return list
}
