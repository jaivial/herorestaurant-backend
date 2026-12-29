package webmail

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

func attachmentPart(typ, disposition, filename string) bool {
	return filename != "" || strings.EqualFold(disposition, "attachment") || (typ != "text/plain" && typ != "text/html")
}

func hasAttachments(body imap.BodyStructure) bool {
	found := false
	if body != nil {
		body.Walk(func(path []int, part imap.BodyStructure) bool {
			if found || len(path) > 24 {
				return false
			}
			if leaf, ok := part.(*imap.BodyStructureSinglePart); ok {
				var disp string
				if d := leaf.Disposition(); d != nil {
					disp = d.Value
				}
				found = attachmentPart(leaf.MediaType(), disp, leaf.Filename())
			}
			return !found
		})
	}
	return found
}

// Titan may not have indexed an APPEND yet. Supplement SEARCH from one
// bounded page of current envelopes; fetching headers does not mark mail read.
func recentMatches(client *imapclient.Client, count uint32, query, filter string, set *imap.UIDSet) error {
	var seq imap.SeqSet
	seq.AddRange(max(count, pageSize)-pageSize+1, count)
	rows, err := client.Fetch(seq, &imap.FetchOptions{UID: true, Flags: true, Envelope: true}).Collect()
	if err != nil {
		return err
	}
	needle := strings.ToLower(query)
	for _, row := range rows {
		if row.UID == 0 || row.Envelope == nil || slices.Contains(row.Flags, imap.FlagDeleted) {
			continue
		}
		m := metadata(row)
		if (filter == "unread" && m.Seen) || (filter == "starred" && !m.Starred) {
			continue
		}
		for _, value := range []string{m.Subject, m.From, m.To, m.Cc} {
			if strings.Contains(strings.ToLower(value), needle) {
				set.AddNum(row.UID)
				break
			}
		}
	}
	return nil
}

func search(client *imapclient.Client, query, filter string, count uint32) ([]imap.UID, error) {
	criteria := &imap.SearchCriteria{NotFlag: []imap.Flag{imap.FlagDeleted}}
	if query != "" {
		criteria.Text = []string{query}
	}
	switch filter {
	case "all", "", "attachments":
	case "unread":
		criteria.NotFlag = append(criteria.NotFlag, imap.FlagSeen)
	case "starred":
		criteria.Flag = []imap.Flag{imap.FlagFlagged}
	default:
		return nil, errInvalid
	}
	res, err := client.UIDSearch(criteria, nil).Wait()
	if err != nil {
		return nil, err
	}
	set, ok := res.All.(imap.UIDSet)
	if !ok || set.Dynamic() {
		return nil, errors.New("webmail: invalid UID search response")
	}
	if query != "" && count > 0 {
		if err := recentMatches(client, count, query, filter, &set); err != nil {
			return nil, err
		}
	}
	// Never expand an unchecked server-supplied range (including max uint32).
	var ids []imap.UID
	for _, r := range set {
		if r.Start == 0 || r.Stop < r.Start || uint64(len(ids))+uint64(r.Stop-r.Start)+1 > 500000 {
			return nil, errLimit
		}
		for uid := r.Start; ; uid++ {
			ids = append(ids, uid)
			if uid == r.Stop {
				break
			}
		}
	}
	if filter != "attachments" {
		return ids, nil
	}
	// IMAP SEARCH cannot match MIME part headers. Scan BODYSTRUCTURE, not
	// message contents, before paging so attachment totals remain accurate.
	if len(ids) > 20000 {
		return nil, errLimit
	}
	var matches []imap.UID
	for batch := range slices.Chunk(ids, 200) {
		opts := &imap.FetchOptions{UID: true, BodyStructure: &imap.FetchItemBodyStructure{Extended: true}}
		rows, err := client.Fetch(imap.UIDSetNum(batch...), opts).Collect()
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row.UID != 0 && hasAttachments(row.BodyStructure) {
				matches = append(matches, row.UID)
			}
		}
	}
	slices.Sort(matches)
	return matches, nil
}

func addresses(addrs []imap.Address) string {
	var values []string
	for _, a := range addrs {
		addr := a.Addr()
		if addr == "" {
			continue
		}
		if a.Name != "" {
			addr = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(a.Name) + `" <` + addr + `>`
		}
		values = append(values, addr)
	}
	return strings.Join(values, ", ")
}

func metadata(row *imapclient.FetchMessageBuffer) Message {
	m := Message{UID: uint32(row.UID), Attachments: []Attachment{}, HasAttachments: hasAttachments(row.BodyStructure)}
	for _, flag := range row.Flags {
		switch flag {
		case imap.FlagSeen:
			m.Seen = true
		case imap.FlagFlagged:
			m.Starred = true
		}
	}
	date := row.InternalDate
	if e := row.Envelope; e != nil {
		m.From, m.To, m.Cc, m.Bcc, m.ReplyTo = addresses(e.From), addresses(e.To), addresses(e.Cc), addresses(e.Bcc), addresses(e.ReplyTo)
		m.Subject, m.MessageID = e.Subject, e.MessageID
		if !e.Date.IsZero() {
			date = e.Date
		}
	}
	m.Date = date.Format(time.RFC3339)
	return m
}

func fetch(client *imapclient.Client, ids []imap.UID, full bool) ([]Message, error) {
	limit := int64(32 << 10)
	if full {
		limit = maxMessage + 1
	}
	section := &imap.FetchItemBodySection{Peek: true, Partial: &imap.SectionPartial{Size: limit}}
	opts := &imap.FetchOptions{UID: true, Flags: true, InternalDate: true, Envelope: true, RFC822Size: true, BodySection: []*imap.FetchItemBodySection{section}}
	if !full {
		opts.BodyStructure = &imap.FetchItemBodyStructure{Extended: true}
	}
	set := imap.UIDSetNum(ids...)
	rows, err := client.Fetch(set, opts).Collect()
	if err != nil {
		return nil, err
	}
	messages := make([]Message, 0, len(rows))
	for _, row := range rows {
		if !set.Contains(row.UID) {
			continue
		}
		raw := row.FindBodySection(section)
		if full && (len(raw) > maxMessage || row.RFC822Size > maxMessage) {
			return nil, errLimit
		}
		if full && (len(raw) == 0 || int64(len(raw)) < row.RFC822Size) {
			return nil, errors.New("webmail: incomplete message")
		}
		m := metadata(row)
		if err := decodeBody(&m, raw, full); err != nil && full {
			return nil, err
		}
		messages = append(messages, m)
	}
	slices.SortFunc(messages, func(a, b Message) int { return cmp.Compare(b.UID, a.UID) })
	return messages, nil
}

// List returns newest UIDs first, 30 per page. Previews are best-effort from
// the first 32 KiB. Searches are bounded at 500k matches (20k for the more
// expensive attachment scan), plus a per-session byte/time budget.
func List(ctx context.Context, c Config, folder, query, filter string, page int) ([]Message, int, uint32, error) {
	if page < 1 || !validLine(query, 1024) {
		return nil, 0, 0, errInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client, err := openIMAP(ctx, c, 24<<20)
	if err != nil {
		return nil, 0, 0, err
	}
	defer client.Close()
	box, err := selectFolder(client, folder, 0, false)
	if err != nil {
		return nil, 0, 0, err
	}
	ids, err := search(client, strings.TrimSpace(query), filter, box.NumMessages)
	if err != nil {
		return nil, 0, 0, err
	}
	total := len(ids)
	if page > (total+pageSize-1)/pageSize {
		return []Message{}, total, box.UIDValidity, nil
	}
	end := total - (page-1)*pageSize
	messages, err := fetch(client, ids[max(end-pageSize, 0):end], false)
	return messages, total, box.UIDValidity, err
}

// Get uses EXAMINE and BODY.PEEK, never setting the Seen flag.
func Get(ctx context.Context, c Config, folder string, validity, uid uint32) (Message, error) {
	if uid == 0 {
		return Message{}, errInvalid
	}
	if validity == 0 {
		return Message{}, ErrUIDValidity
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client, err := openIMAP(ctx, c, maxMessage+4<<20)
	if err != nil {
		return Message{}, err
	}
	defer client.Close()
	if _, err := selectFolder(client, folder, validity, false); err != nil {
		return Message{}, err
	}
	messages, err := fetch(client, []imap.UID{imap.UID(uid)}, true)
	if err != nil {
		return Message{}, err
	}
	if len(messages) == 0 {
		return Message{}, errors.New("webmail: message not found")
	}
	return messages[0], nil
}
