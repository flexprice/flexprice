package nylas

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	ierr "github.com/flexprice/flexprice/internal/errors"
)

// sentFolderTTL is how long a grant's Sent folder ids are reused; they change only if the mailbox is rebuilt.
const sentFolderTTL = time.Hour

// maxFolderPages bounds the folder listing.
const maxFolderPages = 10

var (
	sentFolderMu    sync.Mutex
	sentFolderCache = map[string]sentFolders{}
)

// isSent reports the mailbox's own Sent folder: Google's SENT label, or the folder Microsoft and IMAP mark \Sent.
func (f Folder) isSent() bool {
	if strings.EqualFold(f.ID, "SENT") {
		return true
	}

	for _, a := range f.Attributes {
		if strings.EqualFold(a, `\Sent`) {
			return true
		}
	}

	return false
}

type sentFolders struct {
	ids       []string
	fetchedAt time.Time
}

// IsSent checks Google's SENT label first; Microsoft and IMAP use their own folder ids, which are looked up once per
// grant and cached.
func (c *client) IsSent(ctx context.Context, msg *Message) (bool, error) {
	if msg.InFolders([]string{"SENT"}) {
		return true, nil
	}

	if len(msg.Folders) == 0 {
		return false, nil
	}

	ids, err := c.sentFolderIDs(ctx, msg.GrantID)
	if err != nil {
		return false, err
	}

	return msg.InFolders(ids), nil
}

func (c *client) sentFolderIDs(ctx context.Context, grantID string) ([]string, error) {
	sentFolderMu.Lock()
	cached, ok := sentFolderCache[grantID]
	sentFolderMu.Unlock()

	if ok && clock.Now().Sub(cached.fetchedAt) < sentFolderTTL {
		return cached.ids, nil
	}

	folders, err := c.listFolders(ctx, grantID)
	if err != nil {
		return nil, err
	}

	ids := []string{}

	for _, f := range folders {
		if f.isSent() {
			ids = append(ids, f.ID)
		}
	}

	sentFolderMu.Lock()
	sentFolderCache[grantID] = sentFolders{ids: ids, fetchedAt: clock.Now()}
	sentFolderMu.Unlock()

	return ids, nil
}

// listFolders lists the grant's folders or labels. A listing past the page cap is an error, so a partial Sent set is
// never cached.
func (c *client) listFolders(ctx context.Context, grantID string) ([]Folder, error) {
	var folders []Folder

	cursor := ""

	for page := 0; page < maxFolderPages; page++ {
		query := url.Values{"limit": {"200"}}
		if cursor != "" {
			query.Set("page_token", cursor)
		}

		var out folderListResponse

		path := "/v3/grants/" + url.PathEscape(grantID) + "/folders?" + query.Encode()
		if err := c.do(ctx, http.MethodGet, path, nil, nil, &out); err != nil {
			return nil, err
		}

		folders = append(folders, out.Data...)

		cursor = out.NextCursor
		if cursor == "" {
			break
		}
	}

	if cursor != "" {
		return nil, ierr.NewErrorf("nylas folder listing exceeds %d pages", maxFolderPages).
			WithHint("The mailbox has too many folders to find its Sent folder").
			Mark(ierr.ErrServiceUnavailable)
	}

	return folders, nil
}
