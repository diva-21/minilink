package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/diva-21/minilink/base62"
	"github.com/diva-21/minilink/stores"
	"github.com/redis/go-redis/v9"
)

type link struct {
	Code     string
	Original string
}

type stats struct {
	mu     sync.Mutex
	lats   []time.Duration
	status map[int]int
	errs   map[string]int
	ok     int
	fail   int
}

func newStats() *stats {
	return &stats{status: map[int]int{}, errs: map[string]int{}}
}

func (s *stats) add(code int, lat time.Duration, errMsg string, success bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lats = append(s.lats, lat)
	if code != 0 {
		s.status[code]++
	}
	if success {
		s.ok++
		return
	}
	s.fail++
	if errMsg != "" {
		s.errs[oneLine(errMsg)]++
	}
}

type registry struct {
	mu   sync.Mutex
	seen map[string]string
	dups []string
}

func (r *registry) add(code, original string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen == nil {
		r.seen = map[string]string{}
	}
	if prev, ok := r.seen[code]; ok {
		r.dups = append(r.dups, fmt.Sprintf("%s (%q vs %q)", code, prev, original))
		return false
	}
	r.seen[code] = original
	return true
}

func main() {
	base := flag.String("base", "http://127.0.0.1:8080", "server URL; use 127.0.0.1, not localhost, on Windows")
	writes := flag.Int("writes", 2000, "create requests in the write spike")
	wc := flag.Int("wc", 200, "create concurrency")
	reads := flag.Int("reads", 4000, "redirect requests in the read spike")
	rc := flag.Int("rc", 300, "redirect concurrency")
	hotN := flag.Int("hot", 5, "distinct short codes the read spike hammers")
	sameN := flag.Int("same", 200, "concurrent creates of one identical URL")
	timeout := flag.Duration("timeout", 3*time.Second, "per-request timeout")
	redisAddr := flag.String("redis", "127.0.0.1:6379", "redis for the cold-cache check; empty skips it")
	redisPass := flag.String("redis-pass", "", "redis password")
	raceFor := flag.Duration("race-for", 2*time.Second, "keep reading this long after deletes return")
	raceConc := flag.Int("race-conc", 150, "redirect concurrency during the delete race")
	disableKA := flag.Bool("disable-keepalive", false, "open a new TCP connection per request")
	skipRace := flag.Bool("skip-race", false, "skip delete-vs-redirect")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	client := &http.Client{
		Timeout: *timeout + 500*time.Millisecond,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   2 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			MaxIdleConns:        max(*wc, *rc, *raceConc, 64),
			MaxIdleConnsPerHost: max(*wc, *rc, *raceConc, 64),
			MaxConnsPerHost:     max(*wc, *rc, *raceConc, 64),
			IdleConnTimeout:     30 * time.Second,
			DisableKeepAlives:   *disableKA,
		},
	}

	if err := health(ctx, client, *base, *timeout); err != nil {
		fmt.Fprintf(os.Stderr, "server not ready: %v\n", err)
		os.Exit(1)
	}

	reg := &registry{}
	var correctness, choke bool

	links, choked := writeSpike(ctx, client, reg, *base, *writes, *wc, *timeout)
	choke = choke || choked
	if *sameN > 0 {
		if sameURL(ctx, client, reg, *base, *sameN, *timeout) {
			choke = true
		}
	}

	hot := links
	if *hotN < len(hot) {
		hot = hot[:*hotN]
	}
	if len(hot) == 0 {
		fmt.Println("\nno short codes created; nothing left to hammer")
		os.Exit(1)
	}

	if coldMiss(ctx, client, *base, *redisAddr, *redisPass, *timeout, hot) {
		correctness = true
	}
	readChoke, readBad := readSpike(ctx, client, *base, *reads, *rc, *timeout, hot)
	choke = choke || readChoke
	correctness = correctness || readBad
	if !*skipRace {
		bad, raceChoke := race(ctx, client, reg, *base, *raceConc, *timeout, *raceFor)
		correctness = correctness || bad
		choke = choke || raceChoke
	}

	if idsBad(reg) {
		correctness = true
	}
	printClickSQL(hot)

	switch {
	case correctness:
		fmt.Println("\nRESULT: correctness failed")
		os.Exit(1)
	case choke:
		fmt.Println("\nRESULT: codes stayed unique, but the server choked (timeouts or 5xx)")
	default:
		fmt.Println("\nRESULT: held up; raise -writes/-wc/-reads/-rc")
	}
}

func health(ctx context.Context, client *http.Client, base string, timeout time.Duration) error {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, base+"/health", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET /health -> %d", resp.StatusCode)
	}
	return nil
}

func writeSpike(ctx context.Context, client *http.Client, reg *registry, base string, n, conc int, timeout time.Duration) ([]link, bool) {
	st := newStats()
	out := make([]link, n)
	start := time.Now()
	var done atomic.Int64
	stopPrint := make(chan struct{})
	go tick(stopPrint, &done, n, "write")

	parallel(n, conc, func(i int) {
		defer done.Add(1)
		original := fmt.Sprintf("https://example.com/loadtest/%d", i)
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		t0 := time.Now()
		status, got, msg, err := postCreate(cctx, client, base, original)
		lat := time.Since(t0)
		if err != nil {
			st.add(0, lat, err.Error(), false)
			return
		}
		if status != http.StatusCreated || got.Code == "" || msg != "" {
			if msg == "" {
				msg = fmt.Sprintf("status %d", status)
			}
			st.add(status, lat, msg, false)
			return
		}
		if !reg.add(got.Code, got.Original) {
			st.add(status, lat, "duplicate short code", false)
			return
		}
		out[i] = got
		st.add(status, lat, "", true)
	})
	close(stopPrint)
	choked := st.report("write spike", time.Since(start))

	var links []link
	for _, l := range out {
		if l.Code != "" {
			links = append(links, l)
		}
	}
	fmt.Printf("unique codes stored=%d\n", len(links))
	return links, choked
}

func sameURL(ctx context.Context, client *http.Client, reg *registry, base string, n int, timeout time.Duration) bool {
	st := newStats()
	const original = "https://example.com/loadtest/same"
	start := time.Now()
	parallel(n, n, func(int) {
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		t0 := time.Now()
		status, got, msg, err := postCreate(cctx, client, base, original)
		lat := time.Since(t0)
		if err != nil {
			st.add(0, lat, err.Error(), false)
			return
		}
		if status != http.StatusCreated || got.Code == "" || msg != "" {
			if msg == "" {
				msg = fmt.Sprintf("status %d", status)
			}
			st.add(status, lat, msg, false)
			return
		}
		if !reg.add(got.Code, original) {
			st.add(status, lat, "duplicate short code for identical URL", false)
			return
		}
		st.add(status, lat, "", true)
	})
	fmt.Printf("identical URL %q still has to produce distinct codes\n", original)
	return st.report("same-url burst", time.Since(start))
}

func coldMiss(ctx context.Context, client *http.Client, base, addr, password string, timeout time.Duration, hot []link) bool {
	fmt.Printf("\n== cold cache ==\n")
	if addr == "" {
		fmt.Println("skipped (-redis empty); warm hits will hide the cache-miss redirect bug")
		return false
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr, Password: password})
	defer rdb.Close()
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := rdb.Ping(pctx).Err(); err != nil {
		fmt.Printf("skipped: redis ping: %v\n", err)
		return false
	}
	keys := make([]string, len(hot))
	for i, l := range hot {
		keys[i] = stores.PrefixKey + l.Code
	}
	if err := rdb.Del(pctx, keys...).Err(); err != nil {
		fmt.Printf("DEL failed: %v\n", err)
		return true
	}

	var bad int
	for _, l := range hot {
		cctx, cancel := context.WithTimeout(ctx, timeout)
		status, loc, err := getRedirect(cctx, client, base, l.Code)
		cancel()
		if err != nil || status != http.StatusFound || loc != l.Original {
			bad++
			fmt.Printf("FAIL %s status=%d location=%q err=%v want %q\n", l.Code, status, loc, err, l.Original)
			continue
		}
		fmt.Printf("ok %s -> %s\n", l.Code, loc)
	}
	if bad > 0 {
		fmt.Println("hint: empty Location on a cache miss is the destinationUrl := shadow in Redirect")
	}
	return bad > 0
}

func readSpike(ctx context.Context, client *http.Client, base string, n, conc int, timeout time.Duration, hot []link) (choked, bad bool) {
	st := newStats()
	hits := make([]atomic.Int64, len(hot))
	var wrong, missing atomic.Int64
	start := time.Now()
	var done atomic.Int64
	stopPrint := make(chan struct{})
	go tick(stopPrint, &done, n, "read")

	parallel(n, conc, func(i int) {
		defer done.Add(1)
		h := i % len(hot)
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		t0 := time.Now()
		status, loc, err := getRedirect(cctx, client, base, hot[h].Code)
		lat := time.Since(t0)
		if err != nil {
			st.add(0, lat, err.Error(), false)
			return
		}
		if status == http.StatusFound && loc == hot[h].Original {
			hits[h].Add(1)
			st.add(status, lat, "", true)
			return
		}
		if status == http.StatusFound {
			wrong.Add(1)
			st.add(status, lat, "wrong Location "+loc, false)
			return
		}
		if status == http.StatusNotFound || status == http.StatusBadRequest {
			missing.Add(1)
		}
		st.add(status, lat, fmt.Sprintf("status %d", status), false)
	})
	close(stopPrint)
	choked = st.report("read spike (each 302 also inserts a click)", time.Since(start))
	fmt.Printf("wrong location=%d missing=%d\n", wrong.Load(), missing.Load())
	fmt.Println("302s per hot code (compare with the clicks query below):")
	for i, l := range hot {
		fmt.Printf("  %s %d\n", l.Code, hits[i].Load())
	}
	if wrong.Load() > 0 || missing.Load() > 0 {
		fmt.Println("hint: wrong or empty Location is a correctness bug, not load. 404 on a code this process just created means the row was not visible.")
	}
	return choked, wrong.Load() > 0 || missing.Load() > 0
}

func race(ctx context.Context, client *http.Client, reg *registry, base string, conc int, timeout, hold time.Duration) (bad, choked bool) {
	fmt.Printf("\n== delete vs redirect ==\n")
	const n = 30
	links := make([]link, 0, n)
	for i := range n {
		cctx, cancel := context.WithTimeout(ctx, timeout)
		status, got, msg, err := postCreate(cctx, client, base, fmt.Sprintf("https://example.com/loadtest/race/%d", i))
		cancel()
		if err != nil || status != http.StatusCreated || got.Code == "" || msg != "" {
			fmt.Printf("setup create failed: status=%d err=%v %s\n", status, err, msg)
			continue
		}
		reg.add(got.Code, got.Original)
		links = append(links, got)
	}
	if len(links) == 0 {
		fmt.Println("INCONCLUSIVE: could not create race targets")
		return false, true
	}

	alive := make([]atomic.Int64, len(links))
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var gets, stale, wrong, missing, serverErr atomic.Int64
	st := newStats()

	for range conc {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var i uint64
			for {
				select {
				case <-stop:
					return
				default:
				}
				h := int(i % uint64(len(links)))
				i++
				cctx, cancel := context.WithTimeout(ctx, timeout)
				started := time.Now()
				status, loc, err := getRedirect(cctx, client, base, links[h].Code)
				cancel()
				gets.Add(1)
				if err != nil {
					st.add(0, time.Since(started), err.Error(), false)
					continue
				}
				cut := alive[h].Load()
				switch {
				case status == http.StatusFound && cut > 0 && started.UnixNano() > cut:
					stale.Add(1)
					st.add(status, time.Since(started), "stale redirect after delete", false)
				case status == http.StatusFound && loc != links[h].Original && cut == 0:
					wrong.Add(1)
					st.add(status, time.Since(started), "wrong Location", false)
				case status == http.StatusNotFound && cut == 0:
					missing.Add(1)
					st.add(status, time.Since(started), "404 before delete", false)
				case status >= 500:
					serverErr.Add(1)
					st.add(status, time.Since(started), fmt.Sprintf("status %d", status), false)
				default:
					st.add(status, time.Since(started), "", true)
				}
			}
		}()
	}

	time.Sleep(200 * time.Millisecond)
	var deleted atomic.Int64
	var dwg sync.WaitGroup
	for i := range links {
		dwg.Add(1)
		go func(i int) {
			defer dwg.Done()
			cctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			status, err := deleteCode(cctx, client, base, links[i].Code)
			if err == nil && status == http.StatusOK {
				alive[i].Store(time.Now().UnixNano())
				deleted.Add(1)
			}
		}(i)
	}
	dwg.Wait()
	time.Sleep(hold)
	close(stop)
	wg.Wait()

	fmt.Printf("gets=%d deletes_ok=%d/%d stale_302=%d wrong=%d missing_before_delete=%d 5xx=%d\n",
		gets.Load(), deleted.Load(), len(links), stale.Load(), wrong.Load(), missing.Load(), serverErr.Load())
	if deleted.Load() == 0 {
		fmt.Println("INCONCLUSIVE: no delete succeeded, so the race was not tested")
		return false, true
	}
	if stale.Load() > 0 {
		fmt.Println("FAIL: a GET that started after DELETE returned 200 still got a 302")
	}
	return stale.Load() > 0 || wrong.Load() > 0 || missing.Load() > 0, serverErr.Load() > 0
}

func idsBad(reg *registry) bool {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	fmt.Printf("\n== short codes ==\n")
	if len(reg.dups) > 0 {
		fmt.Printf("FAIL duplicate codes=%d\n", len(reg.dups))
		for i, d := range reg.dups {
			if i == 8 {
				fmt.Printf("  ... %d more\n", len(reg.dups)-i)
				break
			}
			fmt.Printf("  %s\n", d)
		}
	} else {
		fmt.Printf("duplicate codes=0 unique=%d\n", len(reg.seen))
	}

	ids := make([]int64, 0, len(reg.seen))
	seenID := map[int64]string{}
	var invalid, dupIDs int
	for code := range reg.seen {
		id, err := base62.DecodeBase62(code)
		if err != nil {
			invalid++
			fmt.Printf("FAIL invalid code %q: %v\n", code, err)
			continue
		}
		if prev, ok := seenID[id]; ok && prev != code {
			dupIDs++
			fmt.Printf("FAIL id %d encoded as both %q and %q\n", id, prev, code)
		}
		seenID[id] = code
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return true
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	gaps := int(ids[len(ids)-1]-ids[0]+1) - len(seenID)
	fmt.Printf("id range %d..%d gaps=%d\n", ids[0], ids[len(ids)-1], gaps)
	fmt.Println("gaps are not collisions: nextval already advanced, then the insert failed or timed out, or another client inserted during the run")
	return len(reg.dups) > 0 || invalid > 0 || dupIDs > 0
}

func printClickSQL(hot []link) {
	quoted := make([]string, len(hot))
	for i, l := range hot {
		quoted[i] = "'" + strings.ReplaceAll(l.Code, "'", "") + "'"
	}
	fmt.Printf("\nclick rows for the hot codes (a 302 that did not insert a row is a lost click):\n")
	fmt.Printf("SELECT shortcode, count(*) FROM clicks WHERE shortcode IN (%s) GROUP BY 1 ORDER BY 1;\n", strings.Join(quoted, ", "))
}

func postCreate(ctx context.Context, client *http.Client, base, original string) (int, link, string, error) {
	body, err := json.Marshal(map[string]string{"original_url": original})
	if err != nil {
		return 0, link{}, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/create", bytes.NewReader(body))
	if err != nil {
		return 0, link{}, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, link{}, "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	io.Copy(io.Discard, resp.Body)

	var parsed struct {
		Original string `json:"original_url"`
		Short    string `json:"shortened_url"`
		Error    string `json:"error"`
	}
	_ = json.Unmarshal(raw, &parsed)
	if resp.StatusCode != http.StatusCreated {
		msg := parsed.Error
		if msg == "" {
			msg = strings.TrimSpace(string(raw))
		}
		return resp.StatusCode, link{}, msg, nil
	}
	code, err := codeFrom(parsed.Short)
	if err != nil {
		return resp.StatusCode, link{}, err.Error(), nil
	}
	if parsed.Original != original {
		return resp.StatusCode, link{}, "response original_url does not match the request", nil
	}
	return resp.StatusCode, link{Code: code, Original: original}, "", nil
}

func getRedirect(ctx context.Context, client *http.Client, base, code string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/"+url.PathEscape(code), nil)
	if err != nil {
		return 0, "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, resp.Header.Get("Location"), nil
}

func deleteCode(ctx context.Context, client *http.Client, base, code string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, base+"/api/urls/"+url.PathEscape(code), nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

func codeFrom(short string) (string, error) {
	u, err := url.Parse(short)
	if err != nil {
		return "", err
	}
	code := strings.Trim(u.Path, "/")
	if code == "" || strings.Contains(code, "/") {
		return "", fmt.Errorf("bad short url %q", short)
	}
	if _, err := base62.DecodeBase62(code); err != nil {
		return "", err
	}
	return code, nil
}

func parallel(n, conc int, fn func(i int)) {
	if n <= 0 {
		return
	}
	if conc < 1 {
		conc = 1
	}
	if conc > n {
		conc = n
	}
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range conc {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				fn(i)
			}
		}()
	}
	for i := 0; i < n; i++ {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
}

func tick(stop <-chan struct{}, done *atomic.Int64, total int, name string) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			fmt.Printf("  %s %d/%d\n", name, done.Load(), total)
		}
	}
}

func (s *stats) report(name string, elapsed time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := s.ok + s.fail
	rps := 0.0
	if elapsed > 0 {
		rps = float64(total) / elapsed.Seconds()
	}
	fmt.Printf("\n== %s ==\n", name)
	fmt.Printf("requests=%d ok=%d fail=%d rps=%.0f elapsed=%s\n", total, s.ok, s.fail, rps, elapsed.Round(time.Millisecond))
	var p99 time.Duration
	if len(s.lats) > 0 {
		sort.Slice(s.lats, func(i, j int) bool { return s.lats[i] < s.lats[j] })
		p99 = percentile(s.lats, 0.99)
		fmt.Printf("latency p50=%s p95=%s p99=%s max=%s\n",
			percentile(s.lats, 0.50), percentile(s.lats, 0.95), p99, s.lats[len(s.lats)-1])
	}
	fmt.Printf("status %s\n", formatStatus(s.status))
	for _, line := range topErrs(s.errs, 5) {
		fmt.Printf("  err %s\n", line)
	}
	choked := total > 0 && (s.fail*5 >= total || p99 > time.Second)
	if choked {
		fmt.Println("CHOKE: >=20% failed or p99 > 1s")
	}
	return choked
}

func percentile(sorted []time.Duration, p float64) time.Duration {
	i := int(math.Ceil(p*float64(len(sorted)))) - 1
	if i < 0 {
		i = 0
	}
	if i >= len(sorted) {
		i = len(sorted) - 1
	}
	return sorted[i]
}

func formatStatus(m map[int]int) string {
	if len(m) == 0 {
		return "(none)"
	}
	keys := make([]int, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%d=%d", k, m[k])
	}
	return strings.Join(parts, " ")
}

func topErrs(m map[string]int, limit int) []string {
	type kv struct {
		k string
		v int
	}
	all := make([]kv, 0, len(m))
	for k, v := range m {
		all = append(all, kv{k, v})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].v > all[j].v })
	if len(all) > limit {
		all = all[:limit]
	}
	out := make([]string, len(all))
	for i, e := range all {
		out[i] = fmt.Sprintf("%dx %s", e.v, e.k)
	}
	return out
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 160 {
		return s[:160]
	}
	return s
}
