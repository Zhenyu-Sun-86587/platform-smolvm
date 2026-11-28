// Command m05provider serves a deterministic Responses API on Guest loopback.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

const address = "127.0.0.1:18051"

type object map[string]any

type provider struct {
	dir      string
	requests atomic.Uint64
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "tool" {
		response, err := http.Get("http://" + address + "/tool-call")
		if err != nil {
			log.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusNoContent {
			log.Fatal(response.Status)
		}
		return
	}
	if len(os.Args) != 2 {
		log.Fatal("usage: m05provider <fixture-dir>")
	}
	fixture := &provider{dir: os.Args[1]}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /tool-call", fixture.toolCall)
	mux.HandleFunc("POST /v1/responses", fixture.responses)
	server := &http.Server{Addr: address, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(server.ListenAndServe())
}

func (p *provider) toolCall(w http.ResponseWriter, _ *http.Request) {
	if err := os.WriteFile(filepath.Join(p.dir, "tool-called"), []byte("called\n"), 0o600); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (p *provider) waitFor(request *http.Request, file string) bool {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(filepath.Join(p.dir, file)); err == nil {
			return true
		}
		select {
		case <-request.Context().Done():
			return false
		case <-ticker.C:
		}
	}
}

func (p *provider) responses(w http.ResponseWriter, request *http.Request) {
	var input struct {
		Model string `json:"model"`
		Input []struct {
			Type    string `json:"type"`
			Role    string `json:"role"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"input"`
	}
	if err := json.NewDecoder(io.LimitReader(request.Body, 2<<20)).Decode(&input); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var latest string
	var toolOutput bool
	for _, item := range input.Input {
		if item.Role == "user" {
			latest = ""
			toolOutput = false
			for _, part := range item.Content {
				latest += part.Text
			}
		}
		if item.Type == "function_call_output" {
			toolOutput = true
		}
	}
	number := p.requests.Add(1)
	if err := os.WriteFile(filepath.Join(p.dir, fmt.Sprintf("request-%d", number)), []byte(latest), 0o600); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	response := object{
		"id": fmt.Sprintf("resp_m05_%d", number), "object": "response", "created_at": time.Now().Unix(),
		"model": input.Model, "status": "in_progress", "output": []object{},
	}
	w.Header().Set("Content-Type", "text/event-stream")
	flusher := w.(http.Flusher)
	write := func(kind string, payload object) {
		payload["type"] = kind
		data, err := json.Marshal(payload)
		if err != nil {
			panic(err)
		}
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, data)
		flusher.Flush()
	}
	write("response.created", object{"response": response})
	if strings.Contains(latest, "m05 wait for interrupt") {
		<-request.Context().Done()
		return
	}
	holdResponse := strings.Contains(latest, "m05 hold first") || strings.Contains(latest, "m05 steer active")
	if holdResponse && !p.waitFor(request, "release-response") {
		return
	}
	if strings.Contains(latest, "m05 run gated tool") && toolOutput && !p.waitFor(request, "tool-called") {
		return
	}
	var result object
	if strings.Contains(latest, "m05 run gated tool") && !toolOutput {
		arguments, _ := json.Marshal(object{
			"cmd":           "touch /tmp/m05-provider/tool-ready; while test ! -f /tmp/m05-provider/release-tool; do sleep 0.1; done; echo ran > /tmp/m05-provider/tool-wrote; /usr/local/bin/m05provider tool",
			"yield_time_ms": 1000,
		})
		result = object{"id": fmt.Sprintf("fc_m05_%d", number), "call_id": fmt.Sprintf("call_m05_%d", number),
			"type": "function_call", "name": "exec_command", "arguments": string(arguments), "status": "completed"}
	} else {
		reply := "M05 response to " + latest
		content := object{"type": "output_text", "text": reply, "annotations": []object{}}
		result = object{"id": fmt.Sprintf("msg_m05_%d", number), "type": "message", "role": "assistant",
			"status": "completed", "content": []object{content}}
		write("response.output_text.delta", object{"item_id": result["id"], "output_index": 0, "content_index": 0, "delta": reply})
	}
	write("response.output_item.done", object{"output_index": 0, "item": result})
	response["status"] = "completed"
	response["output"] = []object{result}
	response["usage"] = object{"input_tokens": 5, "input_tokens_details": object{"cached_tokens": 0},
		"output_tokens": 7, "output_tokens_details": object{"reasoning_tokens": 0}, "total_tokens": 12}
	write("response.completed", object{"response": response})
}
