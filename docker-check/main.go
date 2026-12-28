// Throwaway: stress one path of the proxy with N clients.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	proxy = "http://127.0.0.1:8080"
	mock  = flag.String("mock", "http://127.0.0.1:8081", "")
	scen  = flag.String("s", "getzone", "")
	n     = flag.Int("n", 64, "")
	dur   = flag.Duration("d", 10*time.Second, "")
	recs  = flag.Int("records", 20, "")
	nz    = flag.Int("zones", 32, "")
	vlen  = flag.Int("vlen", 0, "length of values")
	use   = flag.Int("use", 0, "only the first zones")
	setup = flag.String("setup", "", "write state to file and exit")
	state = flag.String("state", "", "")
)

type zone struct {
	ID    int64
	Token string
}
type st struct {
	Admin, Multi string
	Zones        []zone
}

const key = "load-test-key-load-test"

func call(c *http.Client, method, url, k string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, url, rd)
	req.Header.Set("AccessKey", k)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s %s: %d %s", method, url, resp.StatusCode, b)
	}
	return json.Unmarshal(b, out)
}
func must(err error) {
	if err != nil {
		fmt.Println("FATAL", err)
		os.Exit(2)
	}
}

func doSetup() {
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: insecure()}}
	var s st
	var t struct{ Token string }
	must(call(c, "POST", proxy+"/admin/api/tokens", key, map[string]any{"name": "a", "is_admin": true}, &t))
	s.Admin = t.Token
	acts := []string{"list_zones", "get_zone", "list_records", "add_record", "update_record", "delete_record"}
	var ids []int64
	for i := range *nz {
		var z struct{ Id int64 }
		must(call(c, "POST", *mock+"/admin/zones", key, map[string]any{"domain": fmt.Sprintf("z%d.example", i)}, &z))
		for r := range *recs {
			var x any
			must(call(c, "POST", fmt.Sprintf("%s/admin/zones/%d/records", *mock, z.Id), key,
				map[string]any{"Type": 3, "Name": fmt.Sprintf("_acme-challenge.h%d", r), "Value": fmt.Sprintf("value-of-the-record-%040d", r) + strings.Repeat("v", max(0, *vlen-60)), "Ttl": 300}, &x))
		}
		must(call(c, "POST", proxy+"/admin/api/tokens", s.Admin, map[string]any{"name": fmt.Sprint("t", i), "is_admin": false,
			"zones": []int64{z.Id}, "actions": acts, "record_types": []string{"TXT"}, "record_names": []string{"_acme-challenge", "_acme-challenge.*"}}, &t))
		s.Zones = append(s.Zones, zone{z.Id, t.Token})
		ids = append(ids, z.Id)
	}
	must(call(c, "POST", proxy+"/admin/api/tokens", s.Admin, map[string]any{"name": "multi", "is_admin": false,
		"zones": ids[:min(10, len(ids))], "actions": acts, "record_types": []string{"TXT"}}, &t))
	s.Multi = t.Token
	b, _ := json.Marshal(s)
	must(os.WriteFile(*setup, b, 0o600))
}

func main() {
	flag.Parse()
	if *setup != "" {
		doSetup()
		return
	}
	var s st
	b, err := os.ReadFile(*state)
	must(err)
	must(json.Unmarshal(b, &s))
	if *scen == "failzone" {
		z := s.Zones[len(s.Zones)-1]
		c := &http.Client{Transport: &http.Transport{TLSClientConfig: insecure()}}
		b := strings.NewReader(`{"status":503}`)
		resp, err := c.Post(fmt.Sprintf("%s/admin/zones/%d/failure", *mock, z.ID), "application/json", b)
		must(err)
		fmt.Println("failure:", resp.StatusCode)
		s.Zones = s.Zones[len(s.Zones)-1:]
		*scen = "getzone"
	}
	if *scen == "health" && *n == 1 {
		probe()
		return
	}
	if *use > 0 {
		s.Zones = s.Zones[:*use]
	}
	switch *scen {
	case "bighdr", "idle", "raw", "slowhdr", "noread", "slowbody", "slowbody-bad":
		conns(s)
		return
	}
	client := &http.Client{Timeout: 45 * time.Second, Transport: &http.Transport{MaxIdleConns: *n + 10, MaxIdleConnsPerHost: *n + 10,
		DisableKeepAlives: strings.HasPrefix(*scen, "new-")}}
	ctx, cancel := context.WithTimeout(context.Background(), *dur)
	defer cancel()
	var mu sync.Mutex
	codes := map[string]int{}
	var lat []float64
	var nbytes atomic.Int64
	one := func(method, path, k, body string) (int, []byte) {
		t0 := time.Now()
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req, _ := http.NewRequest(method, proxy+path, rd)
		if k != "" {
			req.Header.Set("AccessKey", k)
		}
		resp, err := client.Do(req)
		code := "neterr"
		var bb []byte
		st := 0
		if err == nil {
			bb, err = io.ReadAll(resp.Body)
			resp.Body.Close()
			nbytes.Add(int64(len(bb)))
			st = resp.StatusCode
			code = fmt.Sprint(st)
			if err != nil {
				code = "cut"
			}
		}
		mu.Lock()
		codes[code]++
		lat = append(lat, float64(time.Since(t0).Microseconds())/1000)
		mu.Unlock()
		if err != nil {
			time.Sleep(200 * time.Millisecond)
		} else if st == 503 {
			time.Sleep(time.Second)
		}
		return st, bb
	}
	var wg sync.WaitGroup
	t0 := time.Now()
	for w := range *n {
		wg.Go(func() {
			z := s.Zones[w%len(s.Zones)]
			zp := fmt.Sprintf("/dnszone/%d", z.ID)
			for i := 0; ctx.Err() == nil; i++ {
				switch strings.TrimPrefix(*scen, "new-") {
				case "getzone":
					one("GET", zp, z.Token, "")
				case "admingetzone":
					one("GET", zp, s.Admin, "")
				case "listrec":
					one("GET", zp+"/records", z.Token, "")
				case "listzones":
					one("GET", "/dnszone", s.Multi, "")
				case "adminlistzones":
					one("GET", "/dnszone", s.Admin, "")
				case "acme":
					_, b := one("PUT", zp+"/records", z.Token, `{"Type":3,"Name":"_acme-challenge.x","Value":"v","Ttl":300}`)
					var r struct{ Id int64 }
					if json.Unmarshal(b, &r) == nil && r.Id != 0 {
						one("DELETE", fmt.Sprintf("%s/records/%d", zp, r.Id), z.Token, "")
					}
				case "badkey":
					one("GET", zp, "wrong-key-wrong-key", "")
				case "nokey":
					one("GET", zp, "", "")
				case "forbidden":
					one("GET", "/dnszone/999999", z.Token, "")
				case "health":
					one("GET", "/health", "", "")
				case "ready":
					one("GET", "/ready", "", "")
				case "bigbody":
					one("PUT", zp+"/records", z.Token, `{"Type":3,"Name":"_acme-challenge.x","Ttl":300,"Value":"`+strings.Repeat("x", 1000000)+`"`)
				default:
					panic("scenario")
				}
			}
		})
	}
	wg.Wait()
	el := time.Since(t0).Seconds()
	sort.Float64s(lat)
	q := func(p float64) float64 { return lat[int(p*float64(len(lat)-1))] }
	fmt.Printf("%.0f/s codes=%v p50=%.0f p99=%.0f max=%.0f MB=%.0f\n", float64(len(lat))/el, codes, q(.5), q(.99), q(1), float64(nbytes.Load())/1e6)
}

// conns opens n connections and holds them.
func conns(s st) {
	var open, bad atomic.Int64
	var wg sync.WaitGroup
	sem := make(chan struct{}, 64)
	stop := time.After(*dur)
	for w := range *n {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			c, err := net.Dial("tcp", "127.0.0.1:8080")
			if err != nil {
				bad.Add(1)
				return
			}
			z := s.Zones[w%len(s.Zones)]
			switch *scen {
			case "idle":
				fmt.Fprintf(c, "GET /health HTTP/1.1\r\nHost: x\r\n\r\n")
				c.SetReadDeadline(time.Now().Add(20 * time.Second))
				if _, err := c.Read(make([]byte, 4096)); err != nil {
					bad.Add(1)
					return
				}
			case "bighdr":
				fmt.Fprintf(c, "GET /health HTTP/1.1\r\nHost: x\r\nX-A: %s", strings.Repeat("b", 30000))
			case "slowhdr":
				fmt.Fprintf(c, "GET /health HTTP/1.1\r\nHost: x\r\nX-A: b")
			case "slowbody", "slowbody-bad":
				if *scen == "slowbody-bad" {
					z.Token = "wrong"
				}
				fmt.Fprintf(c, "PUT /dnszone/%d/records HTTP/1.1\r\nHost: x\r\nAccessKey: %s\r\nContent-Length: 1000000\r\n\r\n%s", z.ID, z.Token, strings.Repeat(" ", 900000))
			case "noread":
				c.(*net.TCPConn).SetReadBuffer(4096)
				fmt.Fprintf(c, "GET /dnszone/%d HTTP/1.1\r\nHost: x\r\nAccessKey: %s\r\n\r\n", z.ID, z.Token)
			}
			open.Add(1)
			keep(c)
		})
	}
	wg.Wait()
	fmt.Printf("open=%d bad=%d\n", open.Load(), bad.Load())
	<-stop
}

var (
	km   sync.Mutex
	kept []net.Conn
)

func keep(c net.Conn) { km.Lock(); kept = append(kept, c); km.Unlock() }

// probe asks for the health like Docker does: a new connection, at most 3 s.
func probe() {
	var ok, bad int
	var worst time.Duration
	for end := time.Now().Add(*dur); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		t := time.Now()
		c := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
		resp, err := c.Get(proxy + "/health")
		if err == nil {
			resp.Body.Close()
		}
		if err == nil && resp.StatusCode == 200 {
			ok++
		} else {
			bad++
		}
		worst = max(worst, time.Since(t))
	}
	fmt.Printf("ok=%d bad=%d worst=%dms\n", ok, bad, worst.Milliseconds())
}
