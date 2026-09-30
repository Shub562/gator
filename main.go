package main

import (
	"context"
	"database/sql"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	_ "github.com/lib/pq"
	"github.com/tesseract/gator/internal/config"
	"github.com/tesseract/gator/internal/database"
)

type state struct {
	cfg *config.Config
	db  *database.Queries
}

type command struct {
	name string
	args []string
}

type commands struct {
	cmdFuncMap map[string]func(*state, command) error
}

type RSSFeed struct {
	Channel struct {
		Title       string    `xml:"title"`
		Link        string    `xml:"link"`
		Description string    `xml:"description"`
		Item        []RSSItem `xml:"item"`
	} `xml:"channel"`
}

type RSSItem struct {
	Title       string `xml:"title"`
	Link        string `xml:"link"`
	Description string `xml:"description"`
	PubDate     string `xml:"pubDate"`
}

func handlerLogin(s *state, cmd command) error {
	if len(cmd.args) == 0 {
		return fmt.Errorf("usage: gator login <username>")
	}

	username := cmd.args[0]

	_, err := s.db.GetUser(context.Background(), username)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("user %q does not exist", username)
	}
	if err != nil {
		return fmt.Errorf("get user: %w", err)
	}

	if err := s.cfg.SetUser(username); err != nil {
		return fmt.Errorf("set current user: %w", err)
	}

	fmt.Printf("Name set successfully to %s\n", username)

	return nil
}

func handlerRegister(s *state, cmd command) error {
	if len(cmd.args) == 0 {
		return fmt.Errorf("usage: gator register <username>")
	}

	username := cmd.args[0]
	ctx := context.Background()

	_, err := s.db.GetUser(ctx, username)

	switch {
	case err == nil:
		return fmt.Errorf("user %q already exists", username)

	case errors.Is(err, sql.ErrNoRows):
		// This is expected: the username is available.

	default:
		return fmt.Errorf("check whether user exists: %w", err)
	}

	now := time.Now()

	user, err := s.db.CreateUser(ctx, database.CreateUserParams{
		ID:        uuid.New(),
		CreatedAt: now,
		UpdatedAt: now,
		Name:      username,
	})
	if err != nil {
		return fmt.Errorf("create user: %w", err)
	}

	if err := s.cfg.SetUser(username); err != nil {
		return fmt.Errorf("set current user: %w", err)
	}

	fmt.Printf("User %s successfully created\n", username)
	fmt.Printf("Created user: %+v\n", user)

	return nil
}

func handlerReset(s *state, cmd command) error {
	err := s.db.DelUsers(context.Background())
	if err != nil {
		return fmt.Errorf("reset users: %w", err)
	}
	return nil
}

func handlerGetUsers(s *state, cmd command) error {
	users, err := s.db.GetUsers(context.Background())
	if err != nil {
		return fmt.Errorf("get users: %w", err)
	}
	for _, user := range users {
		if user.Name == s.cfg.CurrentUserName {
			fmt.Printf("* %+v (current)\n", user.Name)
		} else {
			fmt.Printf("* %+v\n", user.Name)
		}
	}
	return nil
}

func fetchFeed(ctx context.Context, feedURL string) (*RSSFeed, error) {
	req, err := http.NewRequestWithContext(context.Background(), "GET", feedURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("User-Agent", "gator")
	client := &http.Client{}
	httpResp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Invalid response from feed URL: %w", err)
	}
	defer httpResp.Body.Close()

	var feed RSSFeed
	var b []byte
	b, err = io.ReadAll(httpResp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}

	err = xml.Unmarshal(b, &feed)
	if err != nil {
		return nil, fmt.Errorf("unmarshal XML: %w", err)
	}
	return &feed, nil
}

func agg(s *state, cmd command) error {
	// rssFeed, err := fetchFeed(context.Background(), "https://www.wagslane.dev/index.xml")
	// if err != nil {
	// 	return fmt.Errorf("fetch feed: %w", err)
	// }
	// fmt.Println(html.UnescapeString(rssFeed.Channel.Title))
	// fmt.Println(html.UnescapeString(rssFeed.Channel.Description))
	// for _, item := range rssFeed.Channel.Item {
	// 	fmt.Println(html.UnescapeString(item.Title))
	// 	fmt.Println(html.UnescapeString(item.Link))
	// 	fmt.Println(html.UnescapeString(item.Description))
	// 	fmt.Println(html.UnescapeString(item.PubDate))
	// }
	if len(cmd.args) != 1 {
		return fmt.Errorf("usage: gator agg <time_between_reqs>")
	}

	timeBetweenRequests, err := time.ParseDuration(cmd.args[0])
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", cmd.args[0], err)
	}
	ticker := time.NewTicker(timeBetweenRequests)
	defer ticker.Stop()
	for ; ; <-ticker.C {
		scrapeFeeds(s)
	}
	return nil
}

func parsePubDate(pubDate string) (time.Time, error) {
	formats := []string{
		time.RFC1123Z,
		time.RFC1123,
		time.RFC3339,
		time.RFC822Z,
		time.RFC822,
	}

	for _, format := range formats {
		t, err := time.Parse(format, pubDate)
		if err == nil {
			return t, nil
		}
	}

	return time.Time{}, fmt.Errorf("could not parse pubDate %q", pubDate)
}

// func scrapeFeeds(s *state, _ command, _ database.User) error {
func scrapeFeeds(s *state) error {
	ctx := context.Background()

	feed, err := s.db.GetNextFeedToFetch(ctx)
	if err != nil {
		return fmt.Errorf("get next feed to fetch: %w", err)
	}

	err = s.db.MarkFeedFetched(ctx, feed.ID)
	if err != nil {
		return fmt.Errorf("mark feed ID %v fetched: %w", feed.ID, err)
	}

	rssFeed, err := fetchFeed(ctx, feed.Url)
	if err != nil {
		return fmt.Errorf("fetch feed %s: %w", feed.Url, err)
	}

	for _, item := range rssFeed.Channel.Item {
		publishedAt, err := parsePubDate(item.PubDate)
		if err != nil {
			fmt.Printf("couldn't parse date %q for post %q: %v\n", item.PubDate, item.Title, err)
			continue
		}

		_, err = s.db.CreatePost(ctx, database.CreatePostParams{
			ID:          uuid.New(),
			Title:       html.UnescapeString(item.Title),
			Url:         item.Link,
			Description: sql.NullString{String: html.UnescapeString(item.Description), Valid: item.Description != ""},
			PublishedAt: publishedAt,
			FeedID:      feed.ID,
		})
		if err != nil {
			if pqErr, ok := err.(*pq.Error); ok && pqErr.Code == "23505" {
				continue
			}

			fmt.Printf("couldn't create post %q: %v\n", item.Title, err)
			continue
		}
	}

	return nil
}

func handlerBrowse(s *state, cmd command, user database.User) error {
	limit := int32(2)

	if len(cmd.args) > 1 {
		return fmt.Errorf("usage: gator browse [limit]")
	}

	if len(cmd.args) == 1 {
		parsedLimit, err := strconv.Atoi(cmd.args[0])
		if err != nil {
			return fmt.Errorf("invalid limit %q: %w", cmd.args[0], err)
		}
		limit = int32(parsedLimit)
	}

	posts, err := s.db.GetPostsForUser(context.Background(), database.GetPostsForUserParams{
		Name:  user.Name,
		Limit: limit,
	})
	if err != nil {
		return fmt.Errorf("get posts for user: %w", err)
	}

	for _, post := range posts {
		fmt.Printf("Title: %s\n", post.Title)
		fmt.Printf("URL: %s\n", post.Url)
		fmt.Printf("Published: %v\n", post.PublishedAt)
		if post.Description.Valid {
			fmt.Printf("Description: %s\n", post.Description.String)
		}
		fmt.Println()
	}

	return nil
}

// func scrapeFeeds(s *state, _ command, _ database.User) error {
// func scrapeFeeds(s *state) error {
// 	ctx := context.Background()

// 	feed, err := s.db.GetNextFeedToFetch(ctx)
// 	if err != nil {
// 		return fmt.Errorf("get next feed to fetch: %w", err)
// 	}

// 	err = s.db.MarkFeedFetched(ctx, feed.ID)
// 	if err != nil {
// 		return fmt.Errorf("mark feed ID %v fetched: %w", feed.ID, err)
// 	}

// 	rssFeed, err := fetchFeed(ctx, feed.Url)
// 	if err != nil {
// 		return fmt.Errorf("fetch feed %s: %w", feed.Url, err)
// 	}

// 	for _, item := range rssFeed.Channel.Item {
// 		fmt.Println(html.UnescapeString(item.Title))
// 	}

// 	return nil
// }

// func handlerAddFeed(s *state, cmd command) error {
// 	if len(cmd.args) < 2 {
// 		return fmt.Errorf("usage: gator addfeed <name> <url>")
// 	}
// 	name := cmd.args[0]
// 	url := cmd.args[1]
// 	currentUserName := s.cfg.CurrentUserName
// 	user, err := s.db.GetUser(context.Background(), currentUserName)
// 	if err != nil {
// 		return fmt.Errorf("get user: %w", err)
// 	}
// 	userID := user.ID
// 	createFeedParams := database.CreateFeedParams{
// 		ID:     uuid.New(),
// 		Name:   name,
// 		Url:    url,
// 		UserID: userID, // Replace with the actual user ID associated with the current user
// 	}
// 	feed, err := s.db.CreateFeed(context.Background(), createFeedParams)
// 	if err != nil {
// 		fmt.Println("Error creating feed:", err)
// 		return err
// 	}

//		params := database.CreateFeedFollowParams{
//			ID:        uuid.New(),
//			CreatedAt: time.Now(),
//			UpdatedAt: time.Now(),
//			UserID:    userID,
//			FeedID:    feed.ID,
//		}
//		_, err = s.db.CreateFeedFollow(context.Background(), params)
//		if err != nil {
//			return fmt.Errorf("Error creating feed follow row for feed %s", feed.Name)
//		}
//		fmt.Println("Feed added successfully!")
//		return nil
//	}

// func handlerAddFeed(s *state, cmd command) error {
func handlerAddFeed(s *state, cmd command, user database.User) error {
	if len(cmd.args) != 2 {
		return fmt.Errorf("usage: gator addfeed <name> <url>")
	}

	ctx := context.Background()

	name := cmd.args[0]
	url := cmd.args[1]

	// currentUserName := s.cfg.CurrentUserName

	// user, err := s.db.GetUser(ctx, currentUserName)
	// if err != nil {
	// 	return fmt.Errorf("get user: %w", err)
	// }

	createFeedParams := database.CreateFeedParams{
		ID: uuid.New(),
		// CreatedAt: time.Now(),
		// UpdatedAt: time.Now(),
		Name:   name,
		Url:    url,
		UserID: user.ID,
	}

	feed, err := s.db.CreateFeed(ctx, createFeedParams)
	if err != nil {
		return fmt.Errorf("create feed: %w", err)
	}

	params := database.CreateFeedFollowParams{
		ID:        uuid.New(),
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
		UserID:    user.ID,
		FeedID:    feed.ID,
	}

	feedFollow, err := s.db.CreateFeedFollow(ctx, params)
	if err != nil {
		return fmt.Errorf("create feed follow row for feed %s: %w", feed.Name, err)
	}

	fmt.Printf("Feed %s added successfully\n", feed.Name)
	fmt.Printf("%s is now following %s\n", feedFollow.UserName, feedFollow.FeedName)

	return nil
}

func handlerFeeds(s *state, cmd command) error {
	feeds, err := s.db.GetFeeds(context.Background())
	if err != nil {
		return fmt.Errorf("get feeds: %w", err)
	}
	for _, feed := range feeds {
		fmt.Printf("Name: %+v\n", feed.Name)
		fmt.Printf("URL: %+v\n", feed.Url)
		fmt.Printf("User ID: %+v\n", feed.UserID)
		userName, err := s.db.GetUserNameByID(context.Background(), feed.UserID)
		if err != nil {
			return fmt.Errorf("get user name: %w", err)
		}
		fmt.Printf("User Name: %+v\n", userName)
		fmt.Println()
	}
	return nil
}

// func handlerFollow(s *state, cmd command) error {
func handlerFollow(s *state, cmd command, user database.User) error {
	if len(cmd.args) < 1 {
		return fmt.Errorf("usage: gator follow <url>")
	}

	url := cmd.args[0]
	// currentUserName := s.cfg.CurrentUserName
	// user, err := s.db.GetUser(context.Background(), currentUserName)
	// if err != nil {
	// 	return fmt.Errorf("User %v not found in db", currentUserName)
	// }
	userID := user.ID

	feed, err := s.db.GetFeedByURL(context.Background(), url)
	if err != nil {
		return fmt.Errorf("feed with url %v not found in db: %w", url, err)
	}
	feedID := feed.ID

	params := database.CreateFeedFollowParams{
		ID:        uuid.New(),
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
		UserID:    userID,
		FeedID:    feedID,
	}
	row, err := s.db.CreateFeedFollow(context.Background(), params)
	if err != nil {
		return fmt.Errorf("Error fetching row for feed ID %d", feedID)
	}

	fmt.Printf("username: %s", row.UserName)
	fmt.Printf("feedname: %s", row.FeedName)
	return nil
}

// func handlerFollowing(s *state, _ command) error {
func handlerFollowing(s *state, _ command, user database.User) error {
	// currentUserName := s.cfg.CurrentUserName
	currentUserName := user.Name
	feedFollows, err := s.db.GetFeedFollowsForUser(context.Background(), currentUserName)
	if err != nil {
		return fmt.Errorf("User %v not found in db", currentUserName)
	}

	for _, feedFollow := range feedFollows {
		fmt.Printf("%s", feedFollow.FeedName)
	}
	return nil
}

func handlerUnfollow(s *state, cmd command, user database.User) error {
	if len(cmd.args) < 1 {
		return fmt.Errorf("usage: gator unfollow <url>")
	}
	url := cmd.args[0]
	currentUserName := user.Name
	feed, err := s.db.GetFeedByURL(context.Background(), url)
	if err != nil {
		return fmt.Errorf("Error fetching feed for username %s URL %s", currentUserName, url)
	}

	params := database.DelFeedFollowParams{
		UserID: user.ID,
		FeedID: feed.ID,
	}
	err = s.db.DelFeedFollow(context.Background(), params)
	if err != nil {
		return fmt.Errorf("Error unfollowing username %s from URL %s", currentUserName, url)
	}
	return nil
}

func middlewareLoggedIn(handler func(s *state, cmd command, user database.User) error) func(*state, command) error {
	return func(s *state, cmd command) error {
		user, err := s.db.GetUser(context.Background(), s.cfg.CurrentUserName)
		if err != nil {
			return fmt.Errorf("get current user: %w", err)
		}
		return handler(s, cmd, user)
	}
}

func (c *commands) run(s *state, cmd command) error {
	cmdFunc, ok := c.cmdFuncMap[cmd.name]
	if !ok {
		return fmt.Errorf("unknown command: %s", cmd.name)
	}

	return cmdFunc(s, cmd)
}

func (c *commands) register(
	name string,
	f func(*state, command) error,
) {
	c.cmdFuncMap[name] = f
}

func run() error {
	cfg, err := config.Read()
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	dbURL := cfg.DBURL
	db, err := sql.Open("postgres", dbURL)
	dbQueries := database.New(db)

	s := state{
		cfg: &cfg,
		db:  dbQueries,
	}
	cmds := commands{
		cmdFuncMap: make(map[string]func(*state, command) error),
	}
	cmds.register("login", handlerLogin)
	cmds.register("register", handlerRegister)
	cmds.register("reset", handlerReset)
	cmds.register("users", handlerGetUsers)
	cmds.register("agg", agg)
	// cmds.register("addfeed", handlerAddFeed)
	cmds.register("addfeed", middlewareLoggedIn(handlerAddFeed))
	cmds.register("feeds", handlerFeeds)
	// cmds.register("follow", handlerFollow)
	cmds.register("follow", middlewareLoggedIn(handlerFollow))
	// cmds.register("following", handlerFollowing)
	cmds.register("following", middlewareLoggedIn(handlerFollowing))
	cmds.register("unfollow", middlewareLoggedIn(handlerUnfollow))
	cmds.register("browse", middlewareLoggedIn(handlerBrowse))

	// cmds.register("getuser", handlerGetUser)

	args := os.Args
	if len(args) < 2 {
		return fmt.Errorf("usage: gator <command> [arguments]")
	}
	cmd := command{
		name: args[1],
		args: args[2:],
	}
	return cmds.run(&s, cmd)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
