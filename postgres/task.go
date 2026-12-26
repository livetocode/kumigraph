package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The states of a task, as Dgraph names them.
const (
	TaskRunning = "Running"
	TaskSuccess = "Success"
	TaskFailed  = "Failed"
)

// TaskBeat is how often the server that runs a task says that it is still there. Without a word for taskSilence, the
// server is gone, and the task with it.
const (
	TaskBeat    = 10 * time.Second
	taskSilence = time.Minute
)

// keptTasks is how many are remembered.
const keptTasks = 100

// The tasks are in the database, so that every server knows the ones of the others.
const taskTable = `CREATE SCHEMA IF NOT EXISTS kumigraph;
CREATE TABLE IF NOT EXISTS kumigraph.task (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, status text NOT NULL, result text NOT NULL DEFAULT '', updated timestamptz NOT NULL DEFAULT now())`

// AddTask remembers a task that starts, and forgets the oldest ones.
func (s *Store) AddTask(ctx context.Context) (id int64, err error) {
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		// IF NOT EXISTS is not enough for two servers at the same time
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('kumigraph.task', 0))"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, taskTable); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, "INSERT INTO kumigraph.task (status) VALUES ($1) RETURNING id", TaskRunning).Scan(&id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "DELETE FROM kumigraph.task WHERE id <= $1", id-keptTasks)
		return err
	})
	return id, err
}

// SetTask gives the state of a task that runs, and its result once it has one.
func (s *Store) SetTask(ctx context.Context, id int64, status, result string) error {
	_, err := s.Pool.Exec(ctx, "UPDATE kumigraph.task SET status = $2, result = $3, updated = now() WHERE id = $1", id, status, result)
	return err
}

// Task is the state of a task.
type Task struct {
	Status  string // empty when the task is unknown
	Result  string // the directory of an export
	Updated time.Time
}

// Task returns the state of a task.
func (s *Store) Task(ctx context.Context, id int64) (t Task, err error) {
	err = s.Pool.QueryRow(ctx, `SELECT CASE WHEN status = $2 AND updated < now() - $3::interval THEN $4 ELSE status END, result, updated
FROM kumigraph.task WHERE id = $1`, id, TaskRunning, taskSilence, TaskFailed).Scan(&t.Status, &t.Result, &t.Updated)
	var pg *pgconn.PgError
	if errors.Is(err, pgx.ErrNoRows) || errors.As(err, &pg) && pg.Code == "42P01" { // no table, no task yet
		return Task{}, nil
	}
	return t, err
}
