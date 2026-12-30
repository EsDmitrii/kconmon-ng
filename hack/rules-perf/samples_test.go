package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
)

func TestPacketLoss(t *testing.T) {
	s := Series{Value: 5, Period: 5, Loss: 1}
	get := func(t int64) int64 {
		v, err := strconv.ParseInt(string(s.add(nil, t)), 10, 64)
		if err != nil {
			panic(err)
		}
		return v
	}
	const start = 1700000000
	if n := get(start+60) - get(start); n != 54 {
		t.Fatalf("got %d of 60 UDP packets", n)
	}
}

func TestImportWindows(t *testing.T) {
	type line struct {
		Metric     map[string]string
		Values     []float64
		Timestamps []int64
	}
	var mu sync.Mutex
	got := make(map[string][]int64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		d := json.NewDecoder(r.Body)
		for d.More() {
			var row line
			if err := d.Decode(&row); err != nil {
				t.Error(err)
				break
			}
			if len(row.Values) != len(row.Timestamps) {
				t.Error("mismatched values and timestamps")
			}
			name := row.Metric["__name__"]
			got[name] = append(got[name], row.Timestamps...)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	const start = 1700000000
	vm([]Series{
		{Name: "up", Labels: map[string]string{}, constant: []byte("1")},
		{Name: "kconmon:x", Labels: map[string]string{}, record: true, constant: []byte("0")},
	}, start, start+7260, srv.URL)
	mu.Lock()
	defer mu.Unlock()
	for name, step := range map[string]int{"up": 15, "kconmon:x": 30} {
		if len(got[name]) != 7260/step {
			t.Errorf("wrong count for %s", name)
		}
		for i, ts := range got[name] {
			if ts != int64(start+i*step)*1000 {
				t.Fatalf("%s time %d is %d", name, i, ts)
			}
		}
	}
}
