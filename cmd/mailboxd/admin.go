package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/mohamedboukari/bunmail-mailbox/internal/bunmail"
	"github.com/mohamedboukari/bunmail-mailbox/internal/config"
	"github.com/mohamedboukari/bunmail-mailbox/internal/db"
	"github.com/mohamedboukari/bunmail-mailbox/internal/mailboxes"
	"github.com/mohamedboukari/bunmail-mailbox/internal/users"
	"github.com/mohamedboukari/bunmail-mailbox/migrations"
)

// Exit codes besides 0. usageExit is what the flag package and most tools use
// for a command that was typed wrong.
const (
	failureExit = 1
	usageExit   = 2
)

// adminCommand is one command that manages accounts. These run next to the
// service, against the same database, and end at once.
type adminCommand struct {
	// name is the words that select the command.
	name [2]string
	// arguments is what follows the name, for the usage text.
	arguments string
	// count is how many arguments there must be.
	count int
	// bunMail is set for a command that creates or revokes a sending key. The
	// others work without BunMail's settings.
	bunMail bool
	help    string
	run     func(ctx context.Context, service *users.Service, args []string, out io.Writer) error
}

var adminCommands = []adminCommand{
	{[2]string{"user", "add"}, "<address>", 1, false, "create a user with the standard folders", addUser},
	{[2]string{"user", "list"}, "", 0, false, "list the users", listUsers},
	{[2]string{"user", "disable"}, "<address>", 1, true, "stop a user from logging in and sending; mail is still stored", disableUser},
	{[2]string{"user", "enable"}, "<address>", 1, false, "let a disabled user log in again", enableUser},
	{[2]string{"user", "delete"}, "<address> --confirm <address>", 3, true, "delete a user and all their mail, for good", deleteUser},
	{[2]string{"app-password", "add"}, "<address> <device>", 2, true, "create the two passwords of one device and show them once", addAppPassword},
	{[2]string{"app-password", "list"}, "<address>", 1, false, "list the app passwords of a user", listAppPasswords},
	{[2]string{"app-password", "revoke"}, "<address> <device>", 2, true, "stop a device from logging in and sending", revokeAppPassword},
	{[2]string{"sending-key", "renew"}, "<address> <device>", 2, true, "give a device a new password for sending and show it once", renewSendingKey},
}

// sendingUserName is what a mail app sends as the user name next to a sending
// key. BunMail only looks at the key.
const sendingUserName = "apikey"

// errOutput reports a result that could not be printed.
var errOutput = errors.New("the command worked, but its result could not be printed")

// usage lists the commands.
func usage(w io.Writer) {
	var text strings.Builder
	table := tabwriter.NewWriter(&text, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "Usage:\n  mailboxd\trun the service")
	for i := range adminCommands {
		c := &adminCommands[i]
		fmt.Fprintf(table, "  %s\t%s\n", c.synopsis(), c.help)
	}
	fmt.Fprintln(table, "  mailboxd -version\tprint the version")
	// Neither can fail: they write to memory.
	_ = table.Flush()
	// There is nowhere left to report that the usage could not be printed.
	_, _ = io.WriteString(w, text.String())
}

func (c *adminCommand) synopsis() string {
	return strings.TrimSpace("mailboxd " + c.name[0] + " " + c.name[1] + " " + c.arguments)
}

// admin runs the command that args name and returns the exit code. Results go
// to stdout and errors to stderr, as plain text for a person: this is not the
// log of the service.
func admin(ctx context.Context, args []string, lookup config.LookupFunc, stdout, stderr io.Writer) int {
	fail := func(code int, format string, values ...any) int {
		// The exit code still tells when this cannot be printed.
		_, _ = fmt.Fprintf(stderr, "mailboxd: "+format+"\n", values...)
		return code
	}

	var command *adminCommand
	for i := range adminCommands {
		if len(args) >= 2 && adminCommands[i].name == [2]string(args[:2]) {
			command = &adminCommands[i]
		}
	}
	if command == nil {
		code := fail(usageExit, "unknown command %q", strings.Join(args[:min(len(args), 2)], " "))
		usage(stderr)
		return code
	}
	args = args[2:]
	if len(args) != command.count {
		return fail(usageExit, "usage: %s", command.synopsis())
	}

	// Only what the command needs has to be set.
	database, err := config.LoadDatabase(lookup)
	if err != nil {
		return fail(failureExit, "%v", err)
	}
	var keys users.SendingKeys
	if command.bunMail {
		settings, err := config.LoadBunMail(lookup)
		if err != nil {
			return fail(failureExit, "%v", err)
		}
		if keys, err = bunmail.New(settings.URL, settings.APIKey); err != nil {
			return fail(failureExit, "%v", err)
		}
	}
	connectCtx, cancel := context.WithTimeout(ctx, dbConnectTimeout)
	defer cancel()
	pool, err := db.Open(connectCtx, database.URL)
	if err != nil {
		return fail(failureExit, "%v", err)
	}
	defer pool.Close()
	// Migrating is left to the service. A command from a newer version must not
	// change the tables under a service that still runs the old one.
	if err := db.CheckSchema(ctx, pool, migrations.Files); err != nil {
		return fail(failureExit, "%v", err)
	}

	service := users.NewService(users.NewStore(pool), mailboxes.NewService(mailboxes.NewStore(pool)), keys)
	if err := command.run(ctx, service, args, stdout); err != nil {
		return fail(failureExit, "%v", err)
	}
	return 0
}

// printLine writes one line of a result.
func printLine(out io.Writer, format string, values ...any) error {
	if _, err := fmt.Fprintf(out, format+"\n", values...); err != nil {
		return fmt.Errorf("%w: %w", errOutput, err)
	}
	return nil
}

// printChange prints the result of a change that was made, also when a sending
// key still has to be revoked. That is still an error, so a script notices.
func printChange(out io.Writer, err error, format string, values ...any) error {
	if err != nil && !errors.Is(err, users.ErrKeyStillWorks) {
		return err
	}
	return errors.Join(printLine(out, format, values...), err)
}

func addUser(ctx context.Context, service *users.Service, args []string, out io.Writer) error {
	user, err := service.Create(ctx, args[0])
	if err != nil {
		return err
	}
	return printLine(out, "Created %s.\nThey need passwords for each device: mailboxd app-password add %s <device>", user.Address, user.Address)
}

func listUsers(ctx context.Context, service *users.Service, _ []string, out io.Writer) error {
	list, err := service.List(ctx)
	if err != nil {
		return err
	}
	rows := [][]string{{"ADDRESS", "STATUS", "CREATED (UTC)"}}
	for _, user := range list {
		status := "active"
		if user.Disabled {
			status = "disabled"
		}
		rows = append(rows, []string{user.Address, status, formatTime(&user.CreatedAt)})
	}
	return printTable(out, rows)
}

func disableUser(ctx context.Context, service *users.Service, args []string, out io.Writer) error {
	err := service.Disable(ctx, args[0])
	return printChange(out, err, "Disabled %s. Their mail is kept, and new mail is still stored.", args[0])
}

func enableUser(ctx context.Context, service *users.Service, args []string, out io.Writer) error {
	if err := service.Enable(ctx, args[0]); err != nil {
		return err
	}
	return printLine(out, "Enabled %s. Their app passwords work again.\nTo send, each device needs a new key: mailboxd sending-key renew %s <device>", args[0], args[0])
}

// errNotConfirmed reports a delete whose address was not repeated.
var errNotConfirmed = errors.New("nothing was deleted: repeat the same address after --confirm")

func deleteUser(ctx context.Context, service *users.Service, args []string, out io.Writer) error {
	if args[1] != "--confirm" || !strings.EqualFold(args[0], args[2]) {
		return errNotConfirmed
	}
	err := service.Delete(ctx, args[0])
	return printChange(out, err, "Deleted %s, with their app passwords, folders and messages.\nThe message files stay in BLOB_DIR for now.", args[0])
}

func addAppPassword(ctx context.Context, service *users.Service, args []string, out io.Writer) error {
	credentials, err := service.AddAppPassword(ctx, args[0], args[1])
	if err != nil {
		return err
	}
	return printLine(out, `Receiving (IMAP, port 993, SSL/TLS)
  user name  %s
  password   %s
Sending (SMTP, port 465, SSL/TLS)
  user name  %s
  password   %s
This is the only time these passwords are shown.`,
		credentials.Address, credentials.AppPassword.Reveal(), sendingUserName, credentials.SendingKey.Reveal())
}

func listAppPasswords(ctx context.Context, service *users.Service, args []string, out io.Writer) error {
	list, err := service.AppPasswords(ctx, args[0])
	if err != nil {
		return err
	}
	rows := [][]string{{"DEVICE", "STARTS WITH", "CREATED (UTC)", "LAST USED", "REVOKED", "CAN SEND"}}
	for i := range list {
		p := &list[i]
		canSend := "no"
		if p.CanSend {
			canSend = "yes"
		}
		rows = append(rows, []string{p.Name, p.Label, formatTime(&p.CreatedAt), formatTime(p.LastUsedAt), formatTime(p.RevokedAt), canSend})
	}
	return printTable(out, rows)
}

func revokeAppPassword(ctx context.Context, service *users.Service, args []string, out io.Writer) error {
	err := service.RevokeAppPassword(ctx, args[0], args[1])
	return printChange(out, err, "Revoked the app password %q of %s.", args[1], args[0])
}

func renewSendingKey(ctx context.Context, service *users.Service, args []string, out io.Writer) error {
	key, err := service.RenewSendingKey(ctx, args[0], args[1])
	return printChange(out, err, `Sending (SMTP, port 465, SSL/TLS)
  user name  %s
  password   %s
This is the only time this password is shown. The one for receiving stays the same.`, sendingUserName, key.Reveal())
}

// formatTime prints a time in UTC to the minute, and a dash for none.
func formatTime(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.UTC().Format("2006-01-02 15:04")
}

// printTable writes rows in aligned columns.
func printTable(out io.Writer, rows [][]string) error {
	table := tabwriter.NewWriter(out, 0, 0, 3, ' ', 0)
	for _, row := range rows {
		fmt.Fprintln(table, strings.Join(row, "\t"))
	}
	// The table keeps the first error of a write until here.
	if err := table.Flush(); err != nil {
		return fmt.Errorf("%w: %w", errOutput, err)
	}
	return nil
}
