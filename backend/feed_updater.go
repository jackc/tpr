package backend

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/tpr/backend/data"
	"golang.org/x/net/html/charset"
)

type FeedUpdater struct {
	client                   *http.Client
	maxConcurrentFeedFetches int
	pool                     data.DB
	logger                   *slog.Logger
}

func NewFeedUpdater(pool data.DB, logger *slog.Logger) *FeedUpdater {
	feedUpdater := &FeedUpdater{}
	feedUpdater.pool = pool
	feedUpdater.logger = logger
	feedUpdater.client = &http.Client{Timeout: 60 * time.Second}
	feedUpdater.maxConcurrentFeedFetches = 25
	return feedUpdater
}

// KeepFeedsFresh refreshes stale feeds once a minute until ctx is done. When
// ctx is done it stops dispatching feeds, cancels in-flight fetches and
// database calls, and returns once every worker has stopped. A feed whose
// refresh was cut short stays stale and is refreshed on the next run.
func (u *FeedUpdater) KeepFeedsFresh(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}

		startTime := time.Now()
		u.refreshStaleFeeds(ctx, startTime.Add(-10*time.Minute))
		timer.Reset(time.Until(startTime.Add(time.Minute)))
	}
}

// refreshStaleFeeds refreshes every feed not checked since t, with up to
// maxConcurrentFeedFetches at once, and returns when all have finished or
// ctx is done.
func (u *FeedUpdater) refreshStaleFeeds(ctx context.Context, t time.Time) {
	staleFeeds, err := data.GetFeedsUncheckedSince(ctx, u.pool, t)
	if err != nil {
		if ctx.Err() == nil {
			u.logger.Error("GetFeedsUncheckedSince failed", "error", err)
		}
		return
	}
	u.logger.Info("GetFeedsUncheckedSince succeeded", "n", len(staleFeeds))

	staleFeedChan := make(chan data.Feed)
	var wg sync.WaitGroup
	for range u.maxConcurrentFeedFetches {
		wg.Go(func() {
			for feed := range staleFeedChan {
				u.RefreshFeed(ctx, feed)
			}
		})
	}

dispatch:
	for _, sf := range staleFeeds {
		select {
		case staleFeedChan <- sf:
		case <-ctx.Done():
			break dispatch
		}
	}
	close(staleFeedChan)
	wg.Wait()
}

type rawFeed struct {
	url  string
	body []byte
	etag pgtype.Text
}

func (u *FeedUpdater) fetchFeed(ctx context.Context, feedURL string, etag pgtype.Text) (*rawFeed, error) {
	feed := &rawFeed{url: feedURL}

	req, err := http.NewRequestWithContext(ctx, "GET", feed.url, nil)
	if err != nil {
		return nil, err
	}
	if etag.Valid {
		req.Header.Add("If-None-Match", etag.String)
	}

	resp, err := u.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case 200:
		feed.body, err = io.ReadAll(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("Unable to read response body: %v", err)
		}

		feed.etag = newStringFallback(resp.Header.Get("Etag"))

		return feed, nil
	case 304:
		return nil, nil
	default:
		return nil, fmt.Errorf("Bad HTTP response: %s", resp.Status)
	}
}

// RefreshFeed fetches staleFeed and records the result. If ctx is done it
// gives up without recording anything, so the feed stays stale rather than
// being marked as failed.
func (u *FeedUpdater) RefreshFeed(ctx context.Context, staleFeed data.Feed) {
	rawFeed, err := u.fetchFeed(ctx, staleFeed.URL, staleFeed.ETag)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		u.logger.Error("fetchFeed failed", "url", staleFeed.URL, "error", err)
		u.recordFetchFailure(ctx, staleFeed, err.Error())
		return
	}
	// 304 unchanged
	if rawFeed == nil {
		if err := data.UpdateFeedWithFetchUnchanged(ctx, u.pool, staleFeed.ID, time.Now()); err != nil {
			u.logger.Error("save unchanged feed failed", "url", staleFeed.URL, "id", staleFeed.ID, "error", err)
			return
		}
		u.logger.Info("fetchFeed 304 unchanged", "url", staleFeed.URL)
		return
	}

	feed, err := parseFeed(rawFeed.body)
	if err != nil {
		u.logger.Error("parseFeed failed", "url", staleFeed.URL, "error", err)
		u.recordFetchFailure(ctx, staleFeed, fmt.Sprintf("Unable to parse feed: %v", err))
		return
	}

	if err := data.UpdateFeedWithFetchSuccess(ctx, u.pool, staleFeed.ID, feed, rawFeed.etag, time.Now()); err != nil {
		u.logger.Error("save fetched feed failed", "url", staleFeed.URL, "id", staleFeed.ID, "error", err)
		return
	}
	u.logger.Info("refreshFeed succeeded", "url", staleFeed.URL, "id", staleFeed.ID)
}

func (u *FeedUpdater) recordFetchFailure(ctx context.Context, feed data.Feed, failure string) {
	if err := data.UpdateFeedWithFetchFailure(ctx, u.pool, feed.ID, failure, time.Now()); err != nil {
		u.logger.Error("save feed failure failed", "url", feed.URL, "id", feed.ID, "error", err)
	}
}

func parseFeed(body []byte) (f *data.ParsedFeed, err error) {
	f, err = parseRSS(body)
	if err == nil {
		return f, nil
	}

	return parseAtom(body)
}

func parseRSS(body []byte) (*data.ParsedFeed, error) {
	type Item struct {
		Link    string `xml:"link"`
		Title   string `xml:"title"`
		Date    string `xml:"date"`
		PubDate string `xml:"pubDate"`
	}

	type Channel struct {
		Title       string `xml:"title"`
		Description string `xml:"description"`
		Item        []Item `xml:"item"`
	}

	var rss struct {
		Channel Channel `xml:"channel"`
		Item    []Item  `xml:"item"`
	}

	err := parseXML(body, &rss)
	if err != nil {
		return nil, err
	}

	var feed data.ParsedFeed
	if rss.Channel.Title != "" {
		feed.Name = rss.Channel.Title
	} else {
		feed.Name = rss.Channel.Description
	}

	var items []Item
	if len(rss.Item) > 0 {
		items = rss.Item
	} else {
		items = rss.Channel.Item
	}

	feed.Items = make([]data.ParsedItem, len(items))
	for i, item := range items {
		feed.Items[i].URL = item.Link
		feed.Items[i].Title = item.Title
		if item.Date != "" {
			feed.Items[i].PublicationTime, _ = parseTime(item.Date)
		}
		if item.PubDate != "" {
			feed.Items[i].PublicationTime, _ = parseTime(item.PubDate)
		}
	}

	if !feed.IsValid() {
		return nil, errors.New("Invalid RSS")
	}

	return &feed, nil
}

func parseAtom(body []byte) (*data.ParsedFeed, error) {
	type Link struct {
		Href string `xml:"href,attr"`
	}

	type Entry struct {
		Link      Link   `xml:"link"`
		Title     string `xml:"title"`
		Published string `xml:"published"`
		Updated   string `xml:"updated"`
	}

	var atom struct {
		Title string  `xml:"title"`
		Entry []Entry `xml:"entry"`
	}

	err := parseXML(body, &atom)
	if err != nil {
		return nil, err
	}

	var feed data.ParsedFeed
	feed.Name = atom.Title
	feed.Items = make([]data.ParsedItem, len(atom.Entry))
	for i, entry := range atom.Entry {
		feed.Items[i].URL = entry.Link.Href
		feed.Items[i].Title = entry.Title
		if entry.Published != "" {
			feed.Items[i].PublicationTime, _ = parseTime(entry.Published)
		}
		if entry.Updated != "" {
			feed.Items[i].PublicationTime, _ = parseTime(entry.Updated)
		}
	}

	if !feed.IsValid() {
		return nil, errors.New("Invalid Atom")
	}

	return &feed, nil
}

// Parse XML laxly
func parseXML(body []byte, doc interface{}) error {
	buf := bytes.NewBuffer(body)
	decoder := xml.NewDecoder(buf)
	decoder.CharsetReader = charset.NewReaderLabel

	decoder.Entity = xml.HTMLEntity

	return decoder.Decode(doc)
}

// Try multiple time formats one after another until one works or all fail
func parseTime(value string) (pgtype.Timestamptz, error) {
	formats := []string{
		"2006-01-02T15:04:05-07:00",
		"2006-01-02T15:04:05Z",
		time.RFC822,
		"02 Jan 2006 15:04 MST",           // RFC822 with 4 digit year
		"02 Jan 2006 15:04:05 MST",        // RFC822 with 4 digit year and seconds
		"Mon, _2 Jan 2006 15:04:05 MST",   // RFC1123 with 1-2 digit days
		"Mon, _2 Jan 2006 15:04:05 -0700", // RFC1123 with numeric time zone and with 1-2 digit days
		"Mon, _2 Jan 2006",
		"2006-01-02",
	}
	for _, f := range formats {
		t, err := time.Parse(f, value)
		if err == nil {
			return pgtype.Timestamptz{Time: t, Valid: true}, nil
		}
	}

	return pgtype.Timestamptz{}, errors.New("Unable to parse time")
}
