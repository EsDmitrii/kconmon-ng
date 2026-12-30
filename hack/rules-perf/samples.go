// Standalone generator. Build this file directly with go build.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Series struct {
	Name             string
	Labels           map[string]string
	Value            float64
	Period, Loss     int64
	metric, constant []byte
	record           bool
}

func (s *Series) add(b []byte, t int64) []byte {
	if s.Period == 0 || s.Value == 0 {
		return append(b, s.constant...)
	}
	rounds := (t - 1700000000) / s.Period
	return strconv.AppendInt(b, rounds*int64(s.Value)-(rounds/2)*s.Loss, 10)
}

func load(file string) (all []Series, err error) {
	resolved, err := filepath.EvalSymlinks(file)
	if err != nil {
		return nil, err
	}
	dir, err := os.OpenRoot(filepath.Dir(resolved))
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, dir.Close()) }()
	f, err := dir.Open(filepath.Base(resolved))
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var s Series
		if err := json.Unmarshal(sc.Bytes(), &s); err != nil {
			return nil, err
		}
		labels := make([]string, 0, len(s.Labels))
		for k, v := range s.Labels {
			labels = append(labels, k+"="+strconv.Quote(v))
		}
		sort.Strings(labels)
		s.metric = []byte(s.Name + "{" + strings.Join(labels, ",") + "} ")
		s.record = strings.HasPrefix(s.Name, "kconmon:")
		s.constant = strconv.AppendFloat(nil, s.Value, 'f', -1, 64)
		all = append(all, s)
	}
	return all, sc.Err()
}

func live(all []Series) {
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		now := time.Now().Unix()
		buf := bufio.NewWriterSize(w, 1<<18)
		for _, s := range all {
			if !s.record {
				b := append(buf.AvailableBuffer(), s.metric...)
				b = s.add(b, now)
				if _, err := buf.Write(append(b, '\n')); err != nil {
					log.Print(err)
					return
				}
			}
		}
		if err := buf.Flush(); err != nil {
			log.Print(err)
		}
	})
	server := &http.Server{Addr: ":9300", Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(server.ListenAndServe())
}

func om(all []Series, start, end int64) {
	w := bufio.NewWriterSize(os.Stdout, 1<<20)
	for _, s := range all {
		step := int64(15)
		if s.record {
			step = 30
		}
		for t := start; t < end; t += step {
			b := append(w.AvailableBuffer(), s.metric...)
			b = append(s.add(b, t), ' ')
			b = strconv.AppendInt(b, t, 10)
			if _, err := w.Write(append(b, '\n')); err != nil {
				log.Fatal(err)
			}
		}
	}
	if _, err := fmt.Fprintln(w, "# EOF"); err != nil {
		log.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		log.Fatal(err)
	}
}

// A bounded pair of upload streams. Each stream owns complete time series.
func vm(all []Series, start, end int64, endpoint string) {
	target, err := url.Parse(endpoint)
	if err != nil || target.Scheme != "http" || target.Hostname() != "127.0.0.1" {
		log.Fatal("expected a loopback HTTP address for VictoriaMetrics")
	}
	port, err := strconv.ParseUint(target.Port(), 10, 16)
	if err != nil || port == 0 {
		log.Fatal("expected a valid VictoriaMetrics port")
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.FormatUint(port, 10))
	if endpoint != "http://"+addr {
		log.Fatal("expected http://127.0.0.1:<port> for VictoriaMetrics")
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, addr)
			},
		},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	defer client.CloseIdleConnections()
	var wg sync.WaitGroup
	half := len(all) / 2
	for _, partition := range [][]Series{all[:half], all[half:]} {
		wg.Add(1)
		go func(items []Series) {
			defer wg.Done()
			upload(items, start, end, client, addr)
		}(partition)
	}
	wg.Wait()
}

func upload(all []Series, start, end int64, client *http.Client, addr string) {
	for i := range all {
		s := &all[i]
		s.Labels["__name__"] = s.Name
		s.metric, _ = json.Marshal(s.Labels)
		s.Labels = nil
	}
	var b []byte
	send := func() {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://127.0.0.1/api/v1/import", http.NoBody)
		if err != nil {
			log.Fatal(err)
		}
		req.Host = addr
		req.Header.Set("Content-Type", "application/json")
		req.Body = io.NopCloser(bytes.NewReader(b))
		req.ContentLength = int64(len(b))
		resp, err := client.Do(req)
		if err != nil {
			log.Fatal(err)
		}
		msg, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if err := errors.Join(readErr, resp.Body.Close()); err != nil {
			log.Fatal(err)
		}
		if resp.StatusCode != http.StatusNoContent {
			log.Fatalf("VictoriaMetrics returned HTTP %s: %s", strconv.Itoa(resp.StatusCode), strconv.Quote(string(msg)))
		}
		b = b[:0]
	}
	for a := start; a < end; a += 7200 {
		stamps := map[int64][]byte{}
		for _, step := range []int64{15, 30} {
			var ts []byte
			for t := a; t < min(a+7200, end); t += step {
				ts = strconv.AppendInt(ts, t*1000, 10)
				ts = append(ts, ',')
			}
			stamps[step] = append(ts[:len(ts)-1], ']', '}', '\n')
		}
		for _, s := range all {
			step := int64(15)
			if s.record {
				step = 30
			}
			b = append(b, `{"metric":`...)
			b = append(b, s.metric...)
			b = append(b, `,"values":[`...)
			for t := a; t < min(a+7200, end); t += step {
				b = append(s.add(b, t), ',')
			}
			b = append(b[:len(b)-1], `],"timestamps":[`...)
			b = append(b, stamps[step]...)
			if len(b) > 4<<20 {
				send()
			}
		}
		if len(b) > 0 {
			send()
		}
	}
}

func main() {
	all, err := load(os.Args[2])
	if err != nil {
		log.Fatal(err)
	}
	if os.Args[1] == "live" {
		live(all)
		return
	}
	a, _ := strconv.ParseInt(os.Args[3], 10, 64)
	e, _ := strconv.ParseInt(os.Args[4], 10, 64)
	if os.Args[1] == "vm" {
		vm(all, a, e, os.Args[5])
	} else {
		om(all, a, e)
	}
}
