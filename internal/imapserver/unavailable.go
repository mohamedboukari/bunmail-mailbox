package imapserver

import (
	"github.com/emersion/go-imap/v2"
	goimap "github.com/emersion/go-imap/v2/imapserver"
)

// errNotAvailable answers a command that is not built yet.
var errNotAvailable = &imap.Error{
	Type: imap.StatusResponseTypeNo,
	Code: imap.ResponseCodeCannot,
	Text: "Not available yet",
}

// unavailable refuses the commands that are not built yet. A session embeds it
// and overrides what it can do.
type unavailable struct{}

func (unavailable) Select(string, *imap.SelectOptions) (*imap.SelectData, error) {
	return nil, errNotAvailable
}

func (unavailable) Create(string, *imap.CreateOptions) error { return errNotAvailable }

func (unavailable) Delete(string) error { return errNotAvailable }

func (unavailable) Rename(string, string, *imap.RenameOptions) error { return errNotAvailable }

func (unavailable) Subscribe(string) error { return errNotAvailable }

func (unavailable) Unsubscribe(string) error { return errNotAvailable }

func (unavailable) List(*goimap.ListWriter, string, []string, *imap.ListOptions) error {
	return errNotAvailable
}

func (unavailable) Status(string, *imap.StatusOptions) (*imap.StatusData, error) {
	return nil, errNotAvailable
}

func (unavailable) Append(string, imap.LiteralReader, *imap.AppendOptions) (*imap.AppendData, error) {
	return nil, errNotAvailable
}

func (unavailable) Unselect() error { return errNotAvailable }

func (unavailable) Expunge(*goimap.ExpungeWriter, *imap.UIDSet) error { return errNotAvailable }

func (unavailable) Search(goimap.NumKind, *imap.SearchCriteria, *imap.SearchOptions) (*imap.SearchData, error) {
	return nil, errNotAvailable
}

func (unavailable) Fetch(*goimap.FetchWriter, imap.NumSet, *imap.FetchOptions) error {
	return errNotAvailable
}

func (unavailable) Store(*goimap.FetchWriter, imap.NumSet, *imap.StoreFlags, *imap.StoreOptions) error {
	return errNotAvailable
}

func (unavailable) Copy(imap.NumSet, string) (*imap.CopyData, error) { return nil, errNotAvailable }
