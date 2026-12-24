// Package mailboxes holds the folders of each user. For now it only creates
// the ones every user starts with; reading and changing them arrives with the
// IMAP server (#8).
package mailboxes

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
