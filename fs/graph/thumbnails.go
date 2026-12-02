package graph

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ThumbnailURLs maps a thumbnail size name (like "c256x256") to a
// pre-authenticated download URL.
type ThumbnailURLs map[string]string

type thumbnailSize struct {
	URL string `json:"url"`
}

// thumbnailSets decodes a Graph thumbnailSet list, keeping only the requested
// sizes. Graph returns each size as a property of the set.
func thumbnailSets(raw []map[string]json.RawMessage, sizes []string) ThumbnailURLs {
	if len(raw) == 0 {
		return nil
	}
	out := ThumbnailURLs{}
	for _, size := range sizes {
		var t thumbnailSize
		if v, ok := raw[0][size]; ok && json.Unmarshal(v, &t) == nil && t.URL != "" {
			out[size] = t.URL
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// GetChildrenThumbnails returns thumbnail URLs for every child of a folder
// that has thumbnails, keyed by item ID, using one listing request per page.
func GetChildrenThumbnails(dirID string, auth *Auth, sizes []string) (map[string]ThumbnailURLs, error) {
	expand := url.QueryEscape("thumbnails($select=" + strings.Join(sizes, ",") + ")")
	resource := fmt.Sprintf("/me/drive/items/%s/children?$select=id&$top=500&$expand=%s",
		dirID, expand)
	out := make(map[string]ThumbnailURLs)
	for resource != "" {
		body, err := Get(resource, auth)
		if err != nil {
			return out, err
		}
		var page struct {
			Value []struct {
				ID         string                       `json:"id"`
				Thumbnails []map[string]json.RawMessage `json:"thumbnails"`
			} `json:"value"`
			NextLink string `json:"@odata.nextLink"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return out, err
		}
		for _, item := range page.Value {
			if t := thumbnailSets(item.Thumbnails, sizes); t != nil {
				out[item.ID] = t
			}
		}
		resource = strings.TrimPrefix(page.NextLink, GraphURL)
	}
	return out, nil
}

// GetItemThumbnails returns thumbnail URLs for one item (nil if it has none).
func GetItemThumbnails(id string, auth *Auth, sizes []string) (ThumbnailURLs, error) {
	body, err := Get(fmt.Sprintf("/me/drive/items/%s/thumbnails?select=%s",
		id, strings.Join(sizes, ",")), auth)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Value []map[string]json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, err
	}
	return thumbnailSets(resp.Value, sizes), nil
}

// GetItemContentRange downloads bytes [start, start+length) of an item.
func GetItemContentRange(id string, auth *Auth, start, length uint64) ([]byte, error) {
	if length == 0 {
		return nil, nil
	}
	body, err := Get(fmt.Sprintf("/me/drive/items/%s/content", id), auth,
		Header{key: "Range", value: fmt.Sprintf("bytes=%d-%d", start, start+length-1)})
	if err != nil {
		return nil, err
	}
	if uint64(len(body)) > length {
		// server ignored the range and sent the whole file
		if start+length > uint64(len(body)) {
			return nil, errors.New("short content")
		}
		body = body[start : start+length]
	}
	return body, nil
}

// GetPreauthenticated fetches a pre-authenticated URL (thumbnail and download
// URLs from Graph carry their own token), reading at most limit bytes.
func GetPreauthenticated(rawURL string, limit int64) ([]byte, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Get(rawURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		if noteThrottle(resp) {
			return nil, fmt.Errorf("%w: HTTP %d", ErrThrottled, resp.StatusCode)
		}
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, limit))
}

// GetChildrenDownloadURLs returns pre-authenticated download URLs for the
// files in a folder (one listing request per page). Range requests to these
// go straight to the storage servers and don't count against Graph API
// throttling. They expire after about an hour.
func GetChildrenDownloadURLs(dirID string, auth *Auth) (map[string]string, error) {
	resource := fmt.Sprintf("/me/drive/items/%s/children?$top=500", dirID)
	out := make(map[string]string)
	for resource != "" {
		body, err := Get(resource, auth)
		if err != nil {
			return out, err
		}
		var page struct {
			Value []struct {
				ID          string `json:"id"`
				DownloadURL string `json:"@microsoft.graph.downloadUrl"`
			} `json:"value"`
			NextLink string `json:"@odata.nextLink"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return out, err
		}
		for _, item := range page.Value {
			if item.DownloadURL != "" {
				out[item.ID] = item.DownloadURL
			}
		}
		resource = strings.TrimPrefix(page.NextLink, GraphURL)
	}
	return out, nil
}

// GetRangePreauthenticated fetches bytes [start, start+length) from a
// pre-authenticated download URL.
func GetRangePreauthenticated(rawURL string, start, length uint64) ([]byte, error) {
	req, err := http.NewRequest("GET", rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, start+length-1))
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		if noteThrottle(resp) {
			return nil, fmt.Errorf("%w: HTTP %d", ErrThrottled, resp.StatusCode)
		}
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(length)+1))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusPartialContent {
		// whole file sent: cut out the range
		if start+length > uint64(len(body)) {
			if start >= uint64(len(body)) {
				return nil, errors.New("short content")
			}
			length = uint64(len(body)) - start
		}
		body = body[start : start+length]
	}
	if uint64(len(body)) > length {
		body = body[:length]
	}
	return body, nil
}
