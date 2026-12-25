package messages

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

const (
	// maxKeywords is how many keywords (labels) a message can have, and
	// maxKeywordLength how long each can be. All of them are sent with every
	// list of messages.
	maxKeywords      = 32
	maxKeywordLength = 64
)

// systemFlags are the flags that IMAP defines, and that a client can change.
var systemFlags = []string{`\Seen`, `\Answered`, `\Flagged`, `\Deleted`, `\Draft`}

// FlagOp says what a FlagChange does with its flags.
type FlagOp int

// The operations of a FlagChange.
const (
	// SetFlags replaces all flags of the message.
	SetFlags FlagOp = iota
	AddFlags
	RemoveFlags
)

// FlagChange is a change to the flags of messages.
type FlagChange struct {
	Op    FlagOp
	Flags []string
}

// MessageFlags are the flags of one message.
type MessageFlags struct {
	UID   uint32
	Flags []string
}

// FlagResult is what a FlagChange did.
type FlagResult struct {
	// Before and After are the highest MODSEQ in the folder. A session that has
	// seen everything up to Before has now seen everything up to After. They
	// are the same when there was nothing to change.
	Before, After int64
	// Messages are the flags that the messages have now, by ascending UID.
	Messages []MessageFlags
}

// Changes is what happened in a folder since a MODSEQ.
type Changes struct {
	// ModSeq is the highest one in the folder now. When it is still the same,
	// nothing happened, and the rest is empty.
	ModSeq int64
	// Count is the number of messages in the folder. There is no record of the
	// removed ones: whoever knows more messages than this has to list them
	// again.
	Count int
	// Messages are the new ones and those with other flags, by ascending UID.
	Messages []MessageFlags
}

// ChangeFlags changes the flags of the messages with these UIDs in a folder of
// the user: of all of them, or of none when it fails. A message that does not
// exist is left out. It returns ErrBadFlag or ErrFlagLimit for flags that are
// not accepted.
func (s *Service) ChangeFlags(ctx context.Context, userID, mailboxID int64, uids []uint32, change FlagChange) (FlagResult, error) {
	flags, err := normalize(change.Flags)
	if err != nil {
		return FlagResult{}, err
	}
	change.Flags = flags
	result, err := s.store.changeFlags(ctx, userID, mailboxID, uids, change)
	if result.After != result.Before {
		s.watchers.changed(userID)
	}
	return result, err
}

// Changes returns what happened in a folder of the user since it had this
// MODSEQ as its highest.
func (s *Service) Changes(ctx context.Context, userID, mailboxID, since int64) (Changes, error) {
	return s.store.changes(ctx, userID, mailboxID, since)
}

// normalize checks flags and returns each once.
func normalize(flags []string) ([]string, error) {
	var normal []string
	for _, flag := range flags {
		flag, err := normalizeFlag(flag)
		if err != nil {
			return nil, err
		}
		if !hasFlag(normal, flag) {
			normal = append(normal, flag)
		}
		// Checked here already, because each is compared with the ones before.
		if err := checkCount(normal); err != nil {
			return nil, err
		}
	}
	return normal, nil
}

// storable returns the flags that can be stored, each once. It is for a new
// message: that it is kept matters more than all of its labels.
func storable(flags []string) []string {
	kept := []string{}
	for _, flag := range flags {
		flag, err := normalizeFlag(flag)
		if err != nil || hasFlag(kept, flag) {
			continue
		}
		kept = append(kept, flag)
		if checkCount(kept) != nil {
			kept = kept[:len(kept)-1]
		}
	}
	return kept
}

// normalizeFlag checks a flag and returns it the way it is stored. IMAP does
// not distinguish capitals in flags.
func normalizeFlag(flag string) (string, error) {
	if strings.HasPrefix(flag, `\`) {
		known := slices.IndexFunc(systemFlags, func(system string) bool { return strings.EqualFold(system, flag) })
		if known < 0 {
			return "", fmt.Errorf("system flag is unknown: %w", ErrBadFlag)
		}
		return systemFlags[known], nil
	}
	if !isKeyword(flag) {
		return "", fmt.Errorf("keyword has characters that are not allowed: %w", ErrBadFlag)
	}
	if len(flag) > maxKeywordLength {
		return "", fmt.Errorf("keyword of %d characters: %w", len(flag), ErrFlagLimit)
	}
	return flag, nil
}

// isKeyword reports whether text is an atom of IMAP.
func isKeyword(text string) bool {
	return text != "" && !strings.ContainsFunc(text, func(char rune) bool {
		return char <= ' ' || char > '~' || strings.ContainsRune(`(){%*"\]`, char)
	})
}

func hasFlag(flags []string, flag string) bool {
	return slices.ContainsFunc(flags, func(other string) bool { return strings.EqualFold(other, flag) })
}

func checkCount(flags []string) error {
	keywords := 0
	for _, flag := range flags {
		if !strings.HasPrefix(flag, `\`) {
			keywords++
		}
	}
	if keywords > maxKeywords {
		return fmt.Errorf("more than %d keywords: %w", maxKeywords, ErrFlagLimit)
	}
	return nil
}

// apply returns the flags after the change, and whether they are others than
// before.
func (c *FlagChange) apply(current []string) (flags []string, changed bool, err error) {
	flags = []string{}
	if c.Op != SetFlags {
		for _, flag := range current {
			if c.Op == AddFlags || !hasFlag(c.Flags, flag) {
				flags = append(flags, flag)
			}
		}
	}
	if c.Op != RemoveFlags {
		for _, flag := range c.Flags {
			if !hasFlag(flags, flag) {
				flags = append(flags, flag)
			}
		}
	}
	if len(flags) == len(current) && !slices.ContainsFunc(flags, func(flag string) bool { return !hasFlag(current, flag) }) {
		return current, false, nil
	}
	return flags, true, checkCount(flags)
}
