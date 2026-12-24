// Package mailboxes holds the folders of each user: the ones every user starts
// with, and what is in them. Making and changing folders is planned (#17).
package mailboxes

import "errors"

// ErrNoMailbox reports a name that is no folder of this user. It is the same
// whether or not another user has one.
var ErrNoMailbox = errors.New("no such mailbox")

// Delimiter separates the levels of a folder name.
const Delimiter = '/'

// Mailbox is one folder.
type Mailbox struct {
	ID   int64
	Name string
	// SpecialUse is the SPECIAL-USE attribute (RFC 6154), or empty.
	SpecialUse string
}

// Status is what a folder holds. All of it is from the same moment.
type Status struct {
	Mailbox

	UIDValidity uint32
	// UIDNext is higher than the UID of every message.
	UIDNext uint32
	// ModSeq is the highest MODSEQ, which grows with every change.
	ModSeq int64
	// Messages counts all of them, Unseen and Deleted those without \Seen and
	// with \Deleted.
	Messages, Unseen, Deleted uint32
	// Size and DeletedSize are in bytes.
	Size, DeletedSize int64
}

// folder is a mailbox that does not exist yet.
type folder struct {
	name string
	// specialUse is the SPECIAL-USE attribute (RFC 6154), or empty. Mail apps
	// use it to find the folder, whatever its name.
	specialUse string
}

// standardFolders are what every user starts with. Without them a mail app
// makes its own, and each app picks other names.
var standardFolders = []folder{
	{name: "INBOX"},
	{name: "Sent", specialUse: `\Sent`},
	{name: "Drafts", specialUse: `\Drafts`},
	{name: "Trash", specialUse: `\Trash`},
	{name: "Junk", specialUse: `\Junk`},
	{name: "Archive", specialUse: `\Archive`},
}
