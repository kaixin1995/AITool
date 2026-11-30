package proxycore

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDbgStreamRead(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"a\":1}\n\n")
		f.Flush()
		fmt.Fprint(w, "data: {\"a\":2}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		f.Flush()
	}))
	defer up.Close()
	client := &http.Client{}
	req, _ := http.NewRequestWithContext(context.Background(), "POST", up.URL, nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	tmp := make([]byte, 32*1024)
	for i := 0; i < 5; i++ {
		n, err := resp.Body.Read(tmp)
		fmt.Printf("read %d: n=%d err=%v data=%q\n", i, n, err, string(tmp[:max(n,0)]))
		if err != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = io.EOF
}
