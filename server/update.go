package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/livetocode/kumigraph/internal/logs"
	"github.com/livetocode/kumigraph/postgres"
)

// Start prepares the database. The schema that the database keeps wins; input, the one of a file, is only for a database
// that has none, whose tables are then made, or checked when they exist. Several servers may start together: one of them
// does it, and the others wait, then find its schema.
func (s *Server) Start(ctx context.Context) error {
	given := s.input
	err := s.start(ctx, given)
	if errors.Is(err, postgres.ErrOldSchema) {
		slog.InfoContext(ctx, "another server has just prepared the database")
		err = s.start(ctx, given) // once is enough: the database has a schema now
	}
	return err
}

func (s *Server) start(ctx context.Context, given string) error {
	// before the schema: the tables that another server makes meanwhile come with one
	empty, err := s.Store.Empty(ctx)
	if err != nil {
		return err
	}
	if err := s.Refresh(ctx); err != nil {
		return err
	}
	if s.Store.Version > 0 {
		if given != "" && given != s.input {
			slog.WarnContext(ctx, "the database keeps another schema than the file, which is ignored: send it to /admin/schema to change it")
		}
		s.build(ctx)
		return nil
	}
	switch {
	case given == "" && !empty:
		return errors.New("the database has tables and no schema: give the one that they were made for")
	case given == "":
		return nil
	case empty:
		_, err = s.Store.Migrate(ctx, nil, 0, s.Store.Layout, given)
	default:
		err = s.Store.Adopt(ctx, given)
	}
	if err != nil {
		return err
	}
	s.Store.Version = 1
	s.build(ctx)
	return nil
}

// Update changes the schema, and the tables with it, while the server runs. The requests wait meanwhile. After an error
// nothing has changed.
func (s *Server) Update(ctx context.Context, input string) error {
	next, err := compile(input)
	if err != nil {
		return err
	}
	if err := next.schema.Meta().AuthMeta().FetchJWKs(ctx); err != nil {
		return err
	}
	if err := s.updating.take(ctx); err != nil {
		return err
	}
	defer s.updating.leave()
	if err := s.refresh(ctx); err != nil {
		return err
	}
	if input == s.input {
		return nil
	}
	next.layout.Trigram = s.Store.Trigram
	var old *postgres.Layout
	var follow []string
	if s.Store.Version > 0 {
		old = s.Store.Layout
	}
	if s.Follow && old != nil {
		again, err := compile(s.input) // a copy: the requests use the other one, and it stays after an error
		if err != nil {
			return fmt.Errorf("the schema of the database: %w", err)
		}
		again.layout.Trigram = old.Trigram
		old = again.layout
		follow = old.Follow(next.layout)
	}
	s.building.stop() // it holds the tables
	start := time.Now()
	var aside []string
	err = func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if aside, err = s.Store.Migrate(ctx, old, s.Store.Version, next.layout, input); err != nil {
			return err
		}
		s.Store.Version++
		s.use(next)
		s.Store.Pool.Reset() // the connections know the statements of the old tables
		return nil
	}()
	s.build(ctx)
	if err != nil {
		return err
	}
	slog.InfoContext(ctx, "new schema", "version", s.Store.Version, "duration", logs.Seconds(time.Since(start)))
	if len(follow) > 0 {
		slog.InfoContext(ctx, "fields moved with their data", "fields", strings.Join(follow, " "))
	}
	if len(aside) > 0 {
		slog.InfoContext(ctx, "not in the schema any more, and set aside", "fields", strings.Join(aside, " "))
	}
	return nil
}

// Refresh takes the last schema of the database, that another server may have changed.
func (s *Server) Refresh(ctx context.Context) error {
	if err := s.updating.take(ctx); err != nil {
		return err
	}
	defer s.updating.leave()
	return s.refresh(ctx)
}

func (s *Server) refresh(ctx context.Context) error {
	version, input, err := s.Store.Saved(ctx)
	if err != nil || version == s.Store.Version {
		return err
	}
	if version == 0 {
		return errors.New("the database does not keep its schema any more")
	}
	next, err := compile(input)
	if err != nil {
		return fmt.Errorf("the schema of the database: %w", err)
	}
	next.layout.Trigram = s.Store.Trigram
	s.building.stop()
	s.mu.Lock()
	s.Store.Version = version
	s.use(next)
	s.Store.Pool.Reset()
	s.mu.Unlock()
	return nil
}

// Watch follows the changes of schema of the other servers, until ctx ends.
func (s *Server) Watch(ctx context.Context) {
	failed := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
		err := s.Refresh(ctx)
		if err != nil && !failed && ctx.Err() == nil {
			slog.ErrorContext(ctx, "the schema cannot be read", "error", err)
		}
		failed = err != nil
	}
}

// building makes the indexes on the side.
type building struct {
	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
	left   []postgres.Index
}

func (b *building) stop() {
	b.mu.Lock()
	cancel, done := b.cancel, b.done
	b.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

// Indexing lists the predicates whose indexes are being made.
func (b *building) indexing() (predicates []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, i := range b.left {
		predicates = append(predicates, i.Table+"."+i.Column)
	}
	return predicates
}

// build makes the indexes that are missing. The caller holds updating, or is alone. It goes on after the end of ctx, the
// request that changed the schema.
func (s *Server) build(ctx context.Context) {
	b := &s.building
	b.stop()
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done, layout := make(chan struct{}), s.Store.Layout
	b.mu.Lock()
	b.cancel, b.done = cancel, done
	b.mu.Unlock()
	go func() {
		defer close(done)
		defer cancel()
		_, err := s.Store.TuneTo(ctx, layout, func(left []postgres.Index) {
			b.mu.Lock()
			b.left = left
			b.mu.Unlock()
		})
		if err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "the indexes cannot be made", "error", err)
		}
	}()
}

// Close stops what runs on the side, and waits for it: the exports, which leave nothing, and the indexes.
func (s *Server) Close() {
	s.end()
	s.building.stop()
	s.side.Wait()
}

// Wait returns once the indexes are made.
func (s *Server) Wait() {
	s.building.mu.Lock()
	done := s.building.done
	s.building.mu.Unlock()
	if done != nil {
		<-done
	}
}
