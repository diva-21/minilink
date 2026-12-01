package stores

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var ErrNotFound = errors.New("url not found")

type Store struct {
	pool *pgxpool.Pool
}

type URL struct {
	ID          string    `json:"id"`
	OriginalUrl string    `json:"original_url"`
	Shortcode   string    `json:"shortcode"`
	CreatedAt   time.Time `json:"created_at"`
}

type Click struct {
	ID        string    `json:"id"`
	Shortcode string    `json:"shortcode"`
	ClickedAt time.Time `json:"clicked_at"`
}

func InitConnectionDB(ctx context.Context, dbUrl string) (*Store, error) {
	if dbUrl == "" {
		return nil, fmt.Errorf("Invalid db url")
	}
	dbpool, err := pgxpool.New(ctx, dbUrl)

	if err != nil {
		log.Fatal("Error", err)
		return nil, err
	}

	if err := dbpool.Ping(ctx); err != nil {
		dbpool.Close()
		return nil, err
	}

	fmt.Println("Database connected successfully")

	return &Store{
		pool: dbpool,
	}, nil
}

func (s *Store) CloseDB() {
	s.pool.Close()
}

// creates the urls and clicks tables on server startup
func (s *Store) Migrate(ctx context.Context) error {
	tx, err := s.pool.Begin(ctx)

	if err != nil {
		return fmt.Errorf("begin migration transaction : %w", err)
	}

	statements := []string{
		`CREATE TABLE IF NOT EXISTS urls (
				id			 BIGSERIAL	PRIMARY KEY,
				original_url TEXT	NOT NULL,
				shortcode	 TEXT NOT NULL UNIQUE,
				created_at 	 TIMESTAMPTZ NOT NULL DEFAULT now()
	 	);`,
		`CREATE TABLE IF NOT EXISTS clicks (
				id 			BIGSERIAL PRIMARY KEY,
				shortcode 	TEXT 	  NOT NULL REFERENCES urls (shortcode) ON DELETE CASCADE,
				clicked_at  TIMESTAMPTZ NOT NULL DEFAULT now()
		);`,

		`CREATE INDEX IF NOT EXISTS clicks_shortcode_idx ON clicks (shortcode);`,
	}

	for i, stmt := range statements {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("run migration statement %d : %w", i+1, err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("save migration changes : %w", err)
	}
	return nil
}

func (s *Store) InsertUrl(ctx context.Context, id int64, originalUrl, shortcode string) (URL, error) {
	var createdAtTime time.Time
	query := `INSERT INTO urls (id, original_url, shortcode)
			 VALUES ($1, $2, $3)
			 RETURNING created_at
			`
	err := s.pool.QueryRow(ctx, query, id, originalUrl, shortcode).Scan(&createdAtTime)
	if err != nil {
		return URL{}, err
	}

	return URL{
		ID:          strconv.FormatInt(id, 10),
		OriginalUrl: originalUrl,
		Shortcode:   shortcode,
		CreatedAt:   createdAtTime,
	}, nil
}

func (s *Store) NextUrlID(ctx context.Context) (int64, error) {
	var nextID int64
	// format of seq object is {table}_{column}_seq
	query := `SELECT nextval('urls_id_seq');`
	if err := s.pool.QueryRow(ctx, query).Scan(&nextID); err != nil {
		wrapped := fmt.Errorf("fetch next urls id sequence value: %w", err)
		log.Printf("error: %v", wrapped)
		return 0, wrapped
	}
	return nextID, nil
}

// for re-usability
// GetOriginalUrl & RecordClickOnly from RecordClick func. Needed separately to easily add redis funcs in Redirect

func (s *Store) GetOriginalUrl(ctx context.Context, shortCode string) (string, error) {
	var originalUrl string

	query := `SELECT original_url FROM urls WHERE shortcode = $1 `
	err := s.pool.QueryRow(ctx, query, shortCode).Scan(&originalUrl)

	// if its not found in the table
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	// other error
	if err != nil {
		return "", fmt.Errorf("fetch original URL : %w", err)
	}

	return originalUrl, nil

}

func (s *Store) RecordClickOnly(ctx context.Context, shortCode string) (Click, error) {
	var click Click
	var clickId int64

	// now we need to add a row in clicks as result of clicked item
	insertQuery := `INSERT INTO clicks (shortcode)
					VALUES ($1)
					RETURNING id , clicked_at
					`
	err := s.pool.QueryRow(ctx, insertQuery, shortCode).Scan(&clickId, &click.ClickedAt)

	if err != nil {

		// imp error check to resolve race condition btw a redirect & Delete query
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			return Click{}, ErrNotFound
		}
		return Click{}, fmt.Errorf(
			"record click : %w", err,
		)
	}

	click.ID = strconv.FormatInt(clickId, 10)
	click.Shortcode = shortCode
	return click, nil

}

func (s *Store) RecordClick(ctx context.Context, shortCode string) (originalUrl string, click Click, err error) {
	txn, err := s.pool.Begin(ctx)
	if err != nil {
		return "", Click{}, err
	}

	defer txn.Rollback(ctx)

	query := `SELECT original_url FROM urls WHERE shortcode = $1 `
	err = txn.QueryRow(ctx, query, shortCode).Scan(&originalUrl)

	// if its not found in the table
	if errors.Is(err, pgx.ErrNoRows) {
		return "", Click{}, ErrNotFound
	}
	// other error
	if err != nil {
		return "", Click{}, fmt.Errorf("recording the click : %w", err)
	}

	// now we need to add a row in clicks as result of clicked item
	insertQuery := `INSERT INTO clicks (shortcode)
					VALUES ($1)
					RETURNING id , clicked_at
					`
	var clickId int64
	err = txn.QueryRow(ctx, insertQuery, shortCode).Scan(&clickId, &click.ClickedAt)

	if err != nil {

		// imp error check to resolve race condition btw a redirect & Delete query
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			return "", Click{}, ErrNotFound
		}
		return "", Click{}, err
	}

	if err := txn.Commit(ctx); err != nil {
		return "", Click{}, err
	}

	click.ID = strconv.FormatInt(clickId, 10)
	click.Shortcode = shortCode
	return originalUrl, click, nil

}

func (s *Store) DeleteUrlByCode(ctx context.Context, shortCode string) (bool, error) {
	query := `DELETE FROM urls WHERE shortcode = $1 `
	tags, err := s.pool.Exec(ctx, query, shortCode)

	if err != nil {
		return false, fmt.Errorf("delete url %q from urls: %w", shortCode, err)
	}

	return tags.RowsAffected() > 0, nil
}
