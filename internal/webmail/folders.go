package webmail

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

func validFolder(name string) bool { return strings.TrimSpace(name) != "" && validLine(name, 1024) }

func specialRole(box *imap.ListData) string {
	if slices.Contains(box.Attrs, imap.MailboxAttrNoSelect) || slices.Contains(box.Attrs, imap.MailboxAttrNonExistent) {
		return ""
	}
	if strings.EqualFold(box.Mailbox, "INBOX") {
		return "inbox"
	}
	for _, attr := range box.Attrs {
		switch strings.ToLower(string(attr)) {
		case `\sent`:
			return "sent"
		case `\drafts`:
			return "drafts"
		case `\trash`:
			return "trash"
		case `\junk`, `\spam`:
			return "spam"
		case `\archive`, `\all`:
			return "archive"
		}
	}
	return "custom"
}

// Only recognize whole conventional names, never the last component of an
// arbitrary nested folder. A provider's SPECIAL-USE mapping always wins.
func conventionalRole(name string) string {
	switch strings.ToLower(name) {
	case "sent", "sent items", "sent mail", "enviados":
		return "sent"
	case "drafts", "borradores":
		return "drafts"
	case "trash", "deleted items", "papelera":
		return "trash"
	case "spam", "junk", "junk email":
		return "spam"
	case "archive", "archivo":
		return "archive"
	}
	return "custom"
}

func folders(client *imapclient.Client, unread bool) ([]Folder, error) {
	caps := client.Caps()
	opts := &imap.ListOptions{ReturnSpecialUse: caps.Has(imap.CapSpecialUse) && caps.Has(imap.CapListExtended)}
	status := &imap.StatusOptions{NumUnseen: true}
	if unread && caps.Has(imap.CapListStatus) {
		opts.ReturnStatus = status
	}
	boxes, err := client.List("", "*", opts).Collect()
	if err != nil {
		return nil, err
	}
	if len(boxes) > 1024 {
		return nil, errLimit
	}
	result := make([]Folder, 0, len(boxes))
	defined := make(map[string]bool)
	for _, box := range boxes {
		role := specialRole(box)
		if role == "" || !validFolder(box.Mailbox) {
			continue
		}
		defined[role] = true
		folder := Folder{Name: box.Mailbox, Role: role}
		if unread {
			s := box.Status
			if s == nil {
				s, err = client.Status(box.Mailbox, status).Wait()
				if err != nil {
					return nil, err
				}
			}
			if s.NumUnseen != nil {
				folder.Unread = int(*s.NumUnseen)
			}
		}
		result = append(result, folder)
	}
	// A hidden special folder does not make a same-named custom label safe
	// for permanent deletes or private draft/sent copies.
	if caps.Has(imap.CapSpecialUse) || caps.Has("X-GM-EXT-1") {
		return result, nil
	}
	for i, f := range result {
		if role := conventionalRole(f.Name); f.Role == "custom" && !defined[role] {
			result[i].Role = role
			defined[role] = true
		}
	}
	return result, nil
}

func folderForRole(list []Folder, role string) (string, error) {
	for _, f := range list {
		if f.Role == role {
			return f.Name, nil
		}
	}
	return "", fmt.Errorf("webmail: missing %s folder", role)
}

func Folders(ctx context.Context, c Config) ([]Folder, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client, err := openIMAP(ctx, c, 2<<20)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	return folders(client, true)
}

// State uses one STATUS command. Without CONDSTORE it cannot detect flag-only
// changes that leave the unread count unchanged.
func State(ctx context.Context, c Config, folder string) (string, error) {
	if !validFolder(folder) {
		return "", errInvalid
	}
	if strings.EqualFold(folder, "INBOX") {
		folder = "INBOX"
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client, err := openIMAP(ctx, c, 1<<20)
	if err != nil {
		return "", err
	}
	defer client.Close()
	s, err := client.Status(folder, &imap.StatusOptions{UIDValidity: true, UIDNext: true, NumMessages: true, NumUnseen: true, HighestModSeq: client.Caps().Has(imap.CapCondStore)}).Wait()
	if err != nil {
		return "", err
	}
	if s.UIDValidity == 0 || s.NumMessages == nil || s.NumUnseen == nil {
		return "", errors.New("webmail: incomplete mailbox status")
	}
	return fmt.Sprintf("%d:%d:%d:%d:%d", s.UIDValidity, s.UIDNext, *s.NumMessages, *s.NumUnseen, s.HighestModSeq), nil
}

func selectFolder(client *imapclient.Client, folder string, validity uint32, write bool) (*imap.SelectData, error) {
	if !validFolder(folder) {
		return nil, errInvalid
	}
	box, err := client.Select(folder, &imap.SelectOptions{ReadOnly: !write}).Wait()
	if err != nil {
		return nil, err
	}
	if box.UIDValidity == 0 || (validity != 0 && validity != box.UIDValidity) {
		return nil, ErrUIDValidity
	}
	if write && box.ReadOnly {
		return nil, errors.New("webmail: mailbox is read-only")
	}
	return box, nil
}

func setFlag(client *imapclient.Client, ids imap.UIDSet, flag imap.Flag, add bool) error {
	op := imap.StoreFlagsDel
	if add {
		op = imap.StoreFlagsAdd
	}
	return client.Store(ids, &imap.StoreFlags{Op: op, Silent: true, Flags: []imap.Flag{flag}}, nil).Close()
}

// Action never sends CLOSE or unscoped EXPUNGE. On legacy servers COPY must
// finish successfully before marking anything deleted; this fallback is not
// atomic and can leave a second copy if interrupted.
func Action(ctx context.Context, c Config, folder string, validity uint32, uids []uint32, action, target string) error {
	if action == "create" || action == "move" {
		if !validFolder(target) || (action == "move" && strings.EqualFold(folder, target)) {
			return errInvalid
		}
	}
	var ids imap.UIDSet
	if action != "create" {
		if validity == 0 {
			return ErrUIDValidity
		}
		if len(uids) == 0 || len(uids) > 500 {
			return errInvalid
		}
		for _, uid := range uids {
			if uid == 0 {
				return errInvalid
			}
			ids.AddNum(imap.UID(uid))
		}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client, err := openIMAP(ctx, c, 2<<20)
	if err != nil {
		return err
	}
	defer client.Close()
	if action == "create" {
		return client.Create(target, nil).Wait()
	}
	box, err := selectFolder(client, folder, validity, true)
	if err != nil {
		return err
	}
	if box.UIDNext != 0 && ids[len(ids)-1].Stop >= box.UIDNext {
		return errInvalid
	}
	switch action {
	case "read", "unread":
		return setFlag(client, ids, imap.FlagSeen, action == "read")
	case "star", "unstar":
		return setFlag(client, ids, imap.FlagFlagged, action == "star")
	case "delete":
		list, err := folders(client, false)
		if err != nil {
			return err
		}
		var role string
		for _, f := range list {
			if f.Name == folder || (f.Role == "inbox" && strings.EqualFold(folder, "INBOX")) {
				role = f.Role
				break
			}
		}
		if role == "" {
			return errInvalid
		}
		target = ""
		if role != "trash" && role != "drafts" {
			target, err = folderForRole(list, "trash")
			if err != nil {
				return err
			}
		}
	case "move":
	default:
		return errInvalid
	}
	caps := client.Caps()
	if target != "" && caps.Has(imap.CapMove) {
		_, err := client.Move(ids, target).Wait()
		return err
	}
	if !caps.Has(imap.CapUIDPlus) {
		return errors.New("webmail: server lacks safe UID expunge")
	}
	if target != "" {
		if _, err := client.Copy(ids, target).Wait(); err != nil {
			return err
		}
	}
	if err := setFlag(client, ids, imap.FlagDeleted, true); err != nil {
		return err
	}
	return client.UIDExpunge(ids).Close()
}
