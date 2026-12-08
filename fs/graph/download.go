package graph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// downloadStallTimeout aborts a download that has received no data for this
// long. There is deliberately no overall timeout: large files can take a while.
const downloadStallTimeout = 60 * time.Second

// downloadAttempts is how many times a broken download is resumed (with a
// Range request) before giving up.
const downloadAttempts = 3

// GetItemContentStreamContext writes an item's content to output, streaming
// it rather than buffering whole chunks in memory. progress (if not nil) is
// called with bytes written so far and the expected total after every write.
// Cancelling ctx aborts the download promptly. size is the expected size
// (from cached metadata); the server's Content-Length takes precedence.
func GetItemContentStreamContext(ctx context.Context, id string, auth *Auth,
	output io.Writer, size uint64, progress func(done, total uint64)) (uint64, error) {
	total := size
	if progress != nil {
		progress(0, total)
	}

	var n uint64
	for attempt := 0; ; attempt++ {
		offset := n
		written, err := streamContent(ctx, id, auth, n, output, func(length uint64) {
			if length > 0 {
				total = offset + length
			}
		}, func(w uint64) {
			if progress != nil {
				progress(n+w, total)
			}
		})
		n += written
		if err == nil {
			return n, nil
		}
		if ctx.Err() != nil {
			return n, ctx.Err()
		}
		var hErr httpStatusError
		if IsThrottled(err) {
			return n, err
		}
		if attempt+1 >= downloadAttempts || (errors.As(err, &hErr) && (hErr.noRetry || (hErr.code < 500 && hErr.code != 401))) {
			return n, err
		}
	}
}

type httpStatusError struct {
	code    int
	msg     string
	noRetry bool
}

func (e httpStatusError) Error() string { return e.msg }

// streamContent performs one GET of /content starting at offset.
func streamContent(parent context.Context, id string, auth *Auth, offset uint64,
	output io.Writer, onLength func(uint64), progress func(uint64)) (uint64, error) {
	if auth == nil || auth.accessToken() == "" {
		return 0, errors.New("cannot make a request with empty auth")
	}
	auth.Refresh()
	usedToken := auth.accessToken()

	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stall := time.AfterFunc(downloadStallTimeout, cancel)
	defer stall.Stop()

	request, _ := http.NewRequestWithContext(ctx, "GET",
		fmt.Sprintf("%s/me/drive/items/%s/content", graphBaseURL, id), nil)
	request.Header.Set("Authorization", "bearer "+usedToken)
	if offset > 0 {
		request.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()

	if response.StatusCode >= 400 {
		if noteThrottle(response) {
			return 0, fmt.Errorf("%w: HTTP %d", ErrThrottled, response.StatusCode)
		}
		body, _ := io.ReadAll(io.LimitReader(response.Body, 64*1024))
		var gErr graphError
		json.Unmarshal(body, &gErr)
		if response.StatusCode == 401 {
			if _, refreshErr := auth.handleUnauthorized(usedToken); refreshErr != nil {
				if IsOffline(refreshErr) {
					return 0, refreshErr
				}
				return 0, httpStatusError{
					code:    response.StatusCode,
					msg:     fmt.Sprintf("HTTP %d - %s: %s", response.StatusCode, gErr.Error.Code, gErr.Error.Message),
					noRetry: true,
				}
			}
		}
		return 0, httpStatusError{code: response.StatusCode, msg: fmt.Sprintf("HTTP %d - %s: %s",
			response.StatusCode, gErr.Error.Code, gErr.Error.Message)}
	}
	if offset > 0 && response.StatusCode != http.StatusPartialContent {
		return 0, fmt.Errorf("server ignored resume request (HTTP %d)", response.StatusCode)
	}

	if response.ContentLength > 0 {
		onLength(uint64(response.ContentLength))
	}
	cw := &countingWriter{w: output, progress: progress, stall: stall}
	_, err = io.Copy(cw, response.Body)
	if err != nil && parent.Err() == nil && ctx.Err() != nil {
		err = errors.New("download stalled")
	}
	return cw.n, err
}

type countingWriter struct {
	w        io.Writer
	n        uint64
	progress func(uint64)
	stall    *time.Timer
}

func (c *countingWriter) Write(p []byte) (int, error) {
	written, err := c.w.Write(p)
	c.n += uint64(written)
	c.stall.Reset(downloadStallTimeout)
	if c.progress != nil {
		c.progress(c.n)
	}
	return written, err
}
