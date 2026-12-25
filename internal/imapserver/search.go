package imapserver

import (
	"slices"
	"strings"

	"github.com/emersion/go-imap/v2"
	goimap "github.com/emersion/go-imap/v2/imapserver"

	"github.com/mohamedboukari/bunmail-mailbox/internal/messages"
)

// errNoTextSearch answers a search that would have to read the messages.
var errNoTextSearch = &imap.Error{
	Type: imap.StatusResponseTypeNo,
	Code: imap.ResponseCodeCannot,
	Text: "Searching in the text of messages is not available yet",
}

// Search answers SEARCH and UID SEARCH by number, flag, arrival date and size.
// The search in text comes with #17.
func (s *session) Search(kind goimap.NumKind, criteria *imap.SearchCriteria, options *imap.SearchOptions) (*imap.SearchData, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if options.ReturnSave {
		return nil, errNotAvailable
	}
	possible, details := inspect(criteria)
	if !possible {
		return nil, errNoTextSearch
	}

	var result imap.SearchData
	var seqs imap.SeqSet
	var uids imap.UIDSet
	add := func(i int) {
		number := uint32(i) + 1 //nolint:gosec // See count.
		if kind == goimap.NumKindUID {
			number = s.open.uids[i]
			uids.AddNum(imap.UID(number))
		} else {
			seqs.AddNum(number)
		}
		if result.Count == 0 {
			result.Min = number
		}
		result.Max = number
		result.Count++
	}

	place := 0
	for batch := range slices.Chunk(s.open.uids, batchSize) {
		// Without a look at the messages there is nothing to ask for.
		found := make([]messages.Message, len(batch))
		for i, uid := range batch {
			found[i].UID = uid
		}
		if details {
			var err error
			if found, err = s.get("SEARCH", batch); err != nil {
				return nil, err
			}
		}
		for i := range found {
			for s.open.uids[place] != found[i].UID {
				place++
			}
			if s.open.matches(criteria, place, &found[i]) {
				add(place)
			}
		}
	}

	result.All = seqs
	if kind == goimap.NumKindUID {
		result.All = uids
	}
	return &result, nil
}

// inspect reports whether a search is possible, and whether it needs more than
// the numbers of the messages.
func inspect(c *imap.SearchCriteria) (possible, details bool) {
	possible = c.SentSince.IsZero() && c.SentBefore.IsZero() && len(c.Header)+len(c.Body)+len(c.Text) == 0 &&
		c.ModSeq == nil && !slices.ContainsFunc(c.UID, func(set imap.UIDSet) bool { return imap.IsSearchRes(set) })
	details = !c.Since.IsZero() || !c.Before.IsZero() || len(c.Flag)+len(c.NotFlag) > 0 || c.Larger != 0 || c.Smaller != 0
	inner := func(c *imap.SearchCriteria) {
		innerPossible, innerDetails := inspect(c)
		possible, details = possible && innerPossible, details || innerDetails
	}
	for i := range c.Not {
		inner(&c.Not[i])
	}
	for i := range c.Or {
		inner(&c.Or[i][0])
		inner(&c.Or[i][1])
	}
	return possible, details
}

// matches reports whether the message at place i meets all criteria.
func (f *openFolder) matches(c *imap.SearchCriteria, i int, message *messages.Message) bool {
	for _, set := range c.SeqNum {
		if !f.contains(set, i) {
			return false
		}
	}
	for _, set := range c.UID {
		if !f.contains(set, i) {
			return false
		}
	}

	// Both are the start of a day in UTC, like the dates that FETCH shows.
	at := message.InternalDate
	if !c.Since.IsZero() && at.Before(c.Since) || !c.Before.IsZero() && !at.Before(c.Before) {
		return false
	}
	if c.Larger != 0 && message.Size <= c.Larger || c.Smaller != 0 && message.Size >= c.Smaller {
		return false
	}
	has := func(flag imap.Flag) bool {
		return slices.ContainsFunc(message.Flags, func(other string) bool { return strings.EqualFold(other, string(flag)) })
	}
	if slices.ContainsFunc(c.NotFlag, has) {
		return false
	}
	for _, flag := range c.Flag {
		if !has(flag) {
			return false
		}
	}

	for j := range c.Not {
		if f.matches(&c.Not[j], i, message) {
			return false
		}
	}
	for j := range c.Or {
		if !f.matches(&c.Or[j][0], i, message) && !f.matches(&c.Or[j][1], i, message) {
			return false
		}
	}
	return true
}
