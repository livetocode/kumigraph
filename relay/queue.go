package relay

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"go.etcd.io/bbolt"
)

// Entry is a write that the active database got, and that the other one must get.
type Entry struct {
	Seq    uint64      `json:"-"`
	Time   time.Time   `json:"time"`
	Path   string      `json:"path"`
	Header http.Header `json:"header"`
	Body   []byte      `json:"body"`
	Keys   []string    `json:"keys"`
	All    bool        `json:"all,omitempty"` // it may touch any node
	Nodes  []Node      `json:"nodes,omitempty"`
	// Blind: it may add nodes without an @id, so doing it twice adds them twice, and nobody can find them to compare.
	Blind bool `json:"blind,omitempty"`
	// Unknown: nobody knows whether the active database did it. The relay stopped, or lost the connection.
	Unknown bool `json:"unknown,omitempty"`
	resent  bool // the other database may have done it already
}

// Problem is something that is not the same in both databases.
type Problem struct {
	Time   time.Time `json:"time"`
	Kind   string    `json:"kind"`
	Detail string    `json:"detail"`
	Query  string    `json:"query,omitempty"`
	// RequestID is the name of the request, that the logs have too.
	RequestID string `json:"request_id,omitempty"`
}

var (
	intentBucket  = []byte("intents") // sent to the active database, without an answer yet
	queueBucket   = []byte("queue")   // for the other one
	problemBucket = []byte("problems")
	suspectBucket = []byte("suspects") // nodes to read again
	stateBucket   = []byte("state")
)

const maxProblems = 1000 // the last ones are kept

// queue is on the disk: nothing of it is lost when the relay stops, whatever the reason.
type queue struct{ db *bbolt.DB }

func openQueue(name string) (*queue, error) {
	db, err := bbolt.Open(name, 0o600, &bbolt.Options{Timeout: time.Second}) // it holds the data of the users
	if err != nil {
		return nil, err
	}
	db.MaxBatchDelay = time.Millisecond
	q := &queue{db}
	err = db.Update(func(tx *bbolt.Tx) error {
		for _, name := range [][]byte{intentBucket, queueBucket, problemBucket, suspectBucket, stateBucket} {
			if _, err := tx.CreateBucketIfNotExists(name); err != nil {
				return err
			}
		}
		// what was in progress when the relay stopped
		intents := tx.Bucket(intentBucket)
		var keys [][]byte
		if err := intents.ForEach(func(k, v []byte) error {
			var e Entry
			if err := json.Unmarshal(v, &e); err != nil {
				return err
			}
			e.Unknown = true
			keys = append(keys, append([]byte{}, k...))
			return put(tx.Bucket(queueBucket), k, e)
		}); err != nil {
			return err
		}
		for _, k := range keys {
			if err := intents.Delete(k); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return q, nil
}

func put(b *bbolt.Bucket, k []byte, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return b.Put(k, raw)
}

func key(seq uint64) []byte { return binary.BigEndian.AppendUint64(nil, seq) }

// intend keeps e before it is sent, and gives it its number.
func (q *queue) intend(e *Entry) error {
	return q.db.Batch(func(tx *bbolt.Tx) error {
		seq, err := tx.Bucket(queueBucket).NextSequence() // it does not start again when the queue is empty
		if err != nil {
			return err
		}
		e.Seq = seq
		return put(tx.Bucket(intentBucket), key(seq), e)
	})
}

// commit moves e to the queue, once the active database has it.
func (q *queue) commit(e *Entry) error {
	return q.db.Batch(func(tx *bbolt.Tx) error {
		if err := tx.Bucket(intentBucket).Delete(key(e.Seq)); err != nil {
			return err
		}
		return put(tx.Bucket(queueBucket), key(e.Seq), e)
	})
}

// forget drops e, that the active database refused.
func (q *queue) forget(e *Entry) error {
	return q.db.Batch(func(tx *bbolt.Tx) error { return tx.Bucket(intentBucket).Delete(key(e.Seq)) })
}

// done takes e out of the queue.
func (q *queue) done(e *Entry) error {
	return q.db.Batch(func(tx *bbolt.Tx) error { return tx.Bucket(queueBucket).Delete(key(e.Seq)) })
}

// each gives all the entries to f, one at a time: together they may not fit in memory.
func (q *queue) each(f func(*Entry)) error {
	return q.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(queueBucket).ForEach(func(k, v []byte) error {
			e := &Entry{}
			if err := json.Unmarshal(v, e); err != nil {
				return err
			}
			e.Seq = binary.BigEndian.Uint64(k)
			f(e)
			return nil
		})
	})
}

// suspect keeps the node n, that e wrote, until it is cleared.
func (q *queue) suspect(n Node, e *Entry) error {
	return q.db.Batch(func(tx *bbolt.Tx) error {
		k, err := json.Marshal(n)
		if err != nil {
			return err
		}
		return put(tx.Bucket(suspectBucket), k, e)
	})
}

func (q *queue) clear(n Node) error {
	return q.db.Batch(func(tx *bbolt.Tx) error {
		k, err := json.Marshal(n)
		if err != nil {
			return err
		}
		return tx.Bucket(suspectBucket).Delete(k)
	})
}

func (q *queue) suspects() (map[Node]*suspect, error) {
	out := map[Node]*suspect{}
	return out, q.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(suspectBucket).ForEach(func(k, v []byte) error {
			var n Node
			e := &Entry{}
			if err := errors.Join(json.Unmarshal(k, &n), json.Unmarshal(v, e)); err != nil {
				return err
			}
			out[n] = &suspect{entry: e}
			return nil
		})
	})
}

// next returns entries in order, without those that skip wants to leave.
func (q *queue) next(most int, skip func(seq uint64) bool) (out []*Entry, err error) {
	err = q.db.View(func(tx *bbolt.Tx) error {
		c := tx.Bucket(queueBucket).Cursor()
		for k, v := c.First(); k != nil && len(out) < most; k, v = c.Next() {
			seq := binary.BigEndian.Uint64(k)
			if skip(seq) {
				continue
			}
			e := &Entry{}
			if err := json.Unmarshal(v, e); err != nil {
				return err
			}
			e.Seq = seq
			out = append(out, e)
		}
		return nil
	})
	return out, err
}

// empty drops everything, and goes on with the next number.
func (q *queue) empty(name []byte) error {
	return q.db.Update(func(tx *bbolt.Tx) error {
		seq := tx.Bucket(name).Sequence()
		if err := tx.DeleteBucket(name); err != nil {
			return err
		}
		b, err := tx.CreateBucket(name)
		if err != nil {
			return err
		}
		return b.SetSequence(seq)
	})
}

func (q *queue) report(p Problem) error {
	return q.db.Batch(func(tx *bbolt.Tx) error {
		b := tx.Bucket(problemBucket)
		seq, err := b.NextSequence()
		if err != nil {
			return err
		}
		if seq > maxProblems {
			if err := b.Delete(key(seq - maxProblems)); err != nil {
				return err
			}
		}
		return put(b, key(seq), p)
	})
}

// problems returns the last ones first.
func (q *queue) problems() (out []Problem, err error) {
	err = q.db.View(func(tx *bbolt.Tx) error {
		c := tx.Bucket(problemBucket).Cursor()
		for k, v := c.Last(); k != nil; k, v = c.Prev() {
			var p Problem
			if err := json.Unmarshal(v, &p); err != nil {
				return err
			}
			out = append(out, p)
		}
		return nil
	})
	return out, err
}

func (q *queue) state(name string) (v string) {
	_ = q.db.View(func(tx *bbolt.Tx) error { // it only fails once closed
		v = string(tx.Bucket(stateBucket).Get([]byte(name)))
		return nil
	})
	return v
}

func (q *queue) setState(name, v string) error {
	return q.db.Update(func(tx *bbolt.Tx) error { return tx.Bucket(stateBucket).Put([]byte(name), []byte(v)) })
}
