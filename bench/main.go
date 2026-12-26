// Command bench sends the requests of generate.py to one server, and measures the time of each one and how many are
// answered in a second. The requests are the same, in the same order, for each server.
package main

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type benchCase struct {
	Name    string            `json:"name"`
	Bodies  []json.RawMessage `json:"bodies"`
	Writes  bool              `json:"writes"`
	Prepare bool              `json:"prepare"` // send each body once first
	Levels  string            `json:"levels"`  // instead of -c
}

type result struct {
	Case        string    `json:"case"`
	Concurrency int       `json:"concurrency"`
	Seconds     float64   `json:"seconds"`
	Errors      int       `json:"errors"`
	Bytes       int64     `json:"bytes"`
	Millis      []float64 `json:"ms"` // sorted
	Sample      string    `json:"sample,omitempty"`
	Answers     []string  `json:"answers,omitempty"` // a hash of the answer to each body, whatever the order of its lists
}

type bench struct {
	url, run string
	client   *http.Client
	unique   atomic.Int64
}

func main() {
	url := flag.String("url", "", "address of /graphql")
	file := flag.String("cases", "", "the file of generate.py")
	out := flag.String("out", "", "file for the results")
	warm := flag.Duration("warm", 2*time.Second, "warm-up of each case")
	measure := flag.Duration("measure", 4*time.Second, "measure of each case and concurrency")
	levels := flag.String("c", "1,16", "how many requests at once")
	run := flag.String("run", "0", "makes the keys of the written nodes unique")
	only := flag.String("only", "", "names of the cases, separated by commas")
	flag.Parse()
	raw, err := os.ReadFile(*file)
	check(err)
	var cases []benchCase
	check(json.Unmarshal(raw, &cases))
	b := &bench{url: *url, run: *run, client: &http.Client{Timeout: time.Minute, Transport: &http.Transport{MaxIdleConnsPerHost: 64, DisableCompression: true}}}
	var results []result
	for _, c := range cases {
		if *only != "" && !slices.Contains(strings.Split(*only, ","), c.Name) {
			continue
		}
		var answers []string
		if !c.Writes || c.Prepare {
			for _, body := range c.Bodies {
				answer, _, err := b.send(body)
				check(err)
				answers = append(answers, hash(answer))
			}
		}
		b.measure(c, 4, *warm)
		for _, l := range strings.Split(cmp.Or(c.Levels, *levels), ",") {
			n, err := strconv.Atoi(l)
			check(err)
			r := b.measure(c, n, *measure)
			r.Answers, answers = answers, nil
			results = append(results, r)
			fmt.Printf("%-10s c=%-3d %8.1f/s p50 %8.2f p95 %8.2f ms  n=%d errors=%d %s\n", c.Name, n,
				float64(len(r.Millis))/r.Seconds, percentile(r.Millis, 50), percentile(r.Millis, 95), len(r.Millis), r.Errors, r.Sample)
		}
	}
	text, err := json.Marshal(results)
	check(err)
	check(os.WriteFile(*out, text, 0o600))
}

// send gives the answer, and whether it has an error of GraphQL.
func (b *bench) send(body []byte) (answer []byte, failed bool, err error) {
	if bytes.Contains(body, []byte("@U")) {
		body = bytes.ReplaceAll(body, []byte("@U"), []byte(b.run+"-"+strconv.FormatInt(b.unique.Add(1), 10)))
	}
	resp, err := b.client.Post(b.url, "application/json", bytes.NewReader(body)) //nolint:noctx // the client has a timeout
	if err != nil {
		return nil, true, err
	}
	defer resp.Body.Close()
	answer, err = io.ReadAll(resp.Body)
	return answer, err != nil || resp.StatusCode != http.StatusOK || bytes.HasPrefix(answer, []byte(`{"errors"`)), err
}

// measure sends the bodies in turn, for a while, from several clients that wait for their answer.
func (b *bench) measure(c benchCase, clients int, d time.Duration) result {
	var mu sync.Mutex
	var wg sync.WaitGroup
	var next atomic.Int64
	r := result{Case: c.Name, Concurrency: clients}
	order := rand.New(rand.NewSource(int64(clients))).Perm(len(c.Bodies))
	start := time.Now()
	for range clients {
		wg.Go(func() {
			var ms []float64
			var size int64
			errs, sample := 0, ""
			for time.Since(start) < d {
				body := c.Bodies[order[int(next.Add(1)-1)%len(order)]]
				t := time.Now()
				answer, failed, err := b.send(body)
				if failed {
					errs++
					sample = string(answer[:min(len(answer), 300)])
					if err != nil {
						sample = err.Error()
					}
					continue
				}
				ms = append(ms, float64(time.Since(t).Microseconds())/1000)
				size += int64(len(answer))
			}
			mu.Lock()
			defer mu.Unlock()
			r.Millis, r.Bytes, r.Errors, r.Sample = append(r.Millis, ms...), r.Bytes+size, r.Errors+errs, cmp.Or(sample, r.Sample)
		})
	}
	wg.Wait()
	r.Seconds = time.Since(start).Seconds()
	slices.Sort(r.Millis)
	return r
}

// hash is the same for two answers with the same data. The order of a list without a sort is free, and so is the last
// digit of a mean.
func hash(answer []byte) string {
	var v struct{ Data, Errors any }
	if json.Unmarshal(answer, &v) != nil {
		return "not JSON"
	}
	if v.Errors != nil {
		return "error"
	}
	sum := sha256.Sum256([]byte(normal(v.Data)))
	return hex.EncodeToString(sum[:6])
}

func normal(v any) string {
	var parts []string
	switch v := v.(type) {
	case map[string]any:
		for k, x := range v {
			parts = append(parts, k+":"+normal(x))
		}
	case []any:
		for _, x := range v {
			parts = append(parts, normal(x))
		}
	case float64:
		return strconv.FormatFloat(v, 'g', 9, 64)
	default:
		return fmt.Sprintf("%#v", v)
	}
	slices.Sort(parts)
	return "(" + strings.Join(parts, ",") + ")"
}

func percentile(sorted []float64, p int) float64 {
	if len(sorted) == 0 {
		return 0
	}
	return sorted[min(len(sorted)-1, len(sorted)*p/100)]
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
