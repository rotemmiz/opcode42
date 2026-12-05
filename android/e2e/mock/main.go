// Command mock serves a deterministic, local subset of the OpenCode wire API for Android E2E.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	username  = "opencode"
	password  = "fixture"
	directory = "/fixture/project + 100%"
)

type object = map[string]any

type session struct {
	info     object
	messages []object
	busy     bool
}

type fixture struct {
	mu          sync.Mutex
	sequence    int
	sessions    map[string]*session
	subscribers map[chan []byte]struct{}
	pending     map[string]object
	pty         map[string]chan struct{}
}

var diffs = []object{{
	"file": "README.md", "additions": 1, "deletions": 1, "status": "modified",
	"before": "before\n", "after": "after\n",
	"patch": "diff --git a/README.md b/README.md\n--- a/README.md\n+++ b/README.md\n@@ -1 +1 @@\n-before\n+after\n",
}}

func main() {
	port := flag.Int("port", 0, "loopback port (0 lets the OS choose)")
	portFile := flag.String("port-file", "", "write the bound port to this file")
	flag.Parse()
	listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		log.Fatal(err)
	}
	if *portFile != "" {
		if err := os.WriteFile(*portFile, []byte(fmt.Sprint(listener.Addr().(*net.TCPAddr).Port)), 0600); err != nil {
			log.Fatal(err)
		}
	}
	log.Printf("OpenCode fixture listening on %s", listener.Addr())
	f := &fixture{
		sessions: map[string]*session{}, pending: map[string]object{},
		subscribers: map[chan []byte]struct{}{}, pty: map[string]chan struct{}{},
	}
	log.Fatal(http.Serve(listener, f))
}

func reply(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func body(w http.ResponseWriter, r *http.Request) object {
	var value object
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20)).Decode(&value); err != nil {
		http.Error(w, "expected JSON body", http.StatusBadRequest)
	}
	return value
}

func (f *fixture) id(prefix string) string {
	f.sequence++
	return fmt.Sprintf("%s_%012d", prefix, f.sequence)
}

// Called while holding mu. Serialize before broadcasting so later mutations cannot affect events.
func (f *fixture) event(kind string, props object) {
	data, err := json.Marshal(object{"directory": directory, "payload": object{
		"id": f.id("evt"), "type": kind, "properties": props,
	}})
	if err != nil {
		panic(err)
	}
	for ch := range f.subscribers {
		select {
		case ch <- data:
		default:
			close(ch)
			delete(f.subscribers, ch)
		}
	}
}

func (f *fixture) stream(w http.ResponseWriter, r *http.Request) {
	ch := make(chan []byte, 128)
	f.mu.Lock()
	f.subscribers[ch] = struct{}{}
	f.event("server.connected", object{})
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.subscribers, ch)
		f.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	heartbeat := time.NewTicker(5 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case data, open := <-ch:
			if !open {
				return
			}
			_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		case <-heartbeat.C:
			_, _ = fmt.Fprint(w, "data: {\"payload\":{\"type\":\"server.heartbeat\",\"properties\":{}}}\n\n")
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			return
		}
	}
}

func (f *fixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	user, pass, _ := r.BasicAuth()
	if user != username || pass != password {
		w.Header().Set("WWW-Authenticate", `Basic realm="android-e2e"`)
		http.Error(w, "fixture credentials required", http.StatusUnauthorized)
		return
	}
	log.Printf("%s %s", r.Method, r.URL.Path)
	if r.Method == http.MethodGet && r.URL.Path == "/global/event" {
		f.stream(w, r)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if len(parts) == 3 && parts[0] == "pty" && parts[2] == "connect" && r.Method == http.MethodGet {
		f.terminal(w, r, parts[1])
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method + " " + r.URL.Path {
	case "GET /global/health":
		reply(w, object{"healthy": true, "version": "fixture-1"})
	case "GET /project":
		reply(w, []object{{"id": "fixture", "worktree": directory, "sandboxes": []string{}}})
	case "GET /session":
		items := []object{}
		for _, s := range f.sessions {
			items = append(items, s.info)
		}
		slices.SortFunc(items, func(a, b object) int { return strings.Compare(b["id"].(string), a["id"].(string)) })
		reply(w, items)
	case "POST /session":
		s := f.newSession("Untitled")
		reply(w, s.info)
	case "GET /provider":
		reply(w, object{"all": []object{{"id": "fixture", "name": "Fixture provider", "models": object{
			"fixture-model": object{"id": "fixture-model", "name": "Fixture model", "limit": object{"context": 32000},
				"variants": object{"high": object{}, "low": object{}}},
		}}}, "default": object{"fixture": "fixture-model"}, "connected": []string{"fixture"}})
	case "GET /agent":
		reply(w, []object{{"name": "build", "mode": "primary"}, {"name": "plan", "mode": "primary"}})
	case "GET /command":
		reply(w, []object{{"name": "fixture", "description": "Run the fixture command"}})
	case "GET /find/file":
		files := []string{}
		for _, name := range []string{"README.md", "src/main.kt"} {
			if strings.Contains(strings.ToLower(name), strings.ToLower(r.URL.Query().Get("query"))) {
				files = append(files, name)
			}
		}
		reply(w, files)
	case "GET /vcs":
		reply(w, object{"branch": "main"})
	case "GET /vcs/status":
		reply(w, []object{{"file": "README.md", "additions": 1, "deletions": 1, "status": "modified"}})
	case "GET /vcs/diff":
		reply(w, diffs)
	case "GET /permission", "GET /question":
		items := []object{}
		for id, item := range f.pending {
			if strings.HasPrefix(id, parts[0]+"_") {
				items = append(items, item)
			}
		}
		reply(w, items)
	case "POST /pty":
		if value := body(w, r); value == nil {
			return
		} else if value["cwd"] != directory || !inProject(r) {
			http.Error(w, "expected the session directory", http.StatusBadRequest)
			return
		}
		id := f.id("pty")
		f.pty[id] = make(chan struct{})
		reply(w, object{"id": id, "title": "Fixture shell", "status": "running"})
	default:
		switch {
		case parts[0] == "session" && len(parts) >= 2:
			f.sessionRoute(w, r, parts)
		case len(parts) == 3 && (parts[0] == "permission" || parts[0] == "question") && r.Method == http.MethodPost:
			f.answer(w, r, parts)
		case len(parts) == 2 && parts[0] == "pty" && f.pty[parts[1]] != nil && r.Method == http.MethodPut:
			if !inProject(r) {
				http.Error(w, "resize needs session directory", http.StatusBadRequest)
				return
			}
			value := body(w, r)
			if value == nil {
				return
			}
			size, _ := value["size"].(object)
			rows, _ := size["rows"].(float64)
			cols, _ := size["cols"].(float64)
			if rows <= 0 || cols <= 0 {
				http.Error(w, "resize needs positive rows and columns", http.StatusBadRequest)
				return
			}
			ready := f.pty[parts[1]]
			select {
			case <-ready:
			default:
				close(ready)
			}
			reply(w, object{"id": parts[1], "status": "running"})
		default:
			http.Error(w, "unhandled fixture route", http.StatusNotFound)
		}
	}
}

func (f *fixture) newSession(title string) *session {
	id := f.id("ses")
	now := time.Now().UnixMilli()
	s := &session{messages: []object{}, info: object{
		"id": id, "title": title, "directory": directory, "projectID": "fixture",
		"time": object{"created": now, "updated": now}, "version": "fixture-1",
	}}
	f.sessions[id] = s
	f.sessionEvent("session.created", s)
	return s
}

func (f *fixture) sessionEvent(kind string, s *session) {
	f.event(kind, object{"sessionID": s.info["id"], "info": s.info})
}

func (f *fixture) sessionRoute(w http.ResponseWriter, r *http.Request, parts []string) {
	id := parts[1]
	s := f.sessions[id]
	if s == nil {
		http.Error(w, "unknown session", http.StatusNotFound)
		return
	}
	action := ""
	if len(parts) == 3 {
		action = parts[2]
	}
	switch r.Method + " " + action {
	case "GET ":
		reply(w, s.info)
	case "GET message":
		reply(w, s.messages)
	case "PATCH ":
		value := body(w, r)
		if value == nil {
			return
		}
		timing := s.info["time"].(object)
		if title, ok := value["title"].(string); ok {
			s.info["title"] = title
		}
		if times, ok := value["time"].(object); ok && times["archived"] != nil {
			timing["archived"] = times["archived"]
		}
		timing["updated"] = time.Now().UnixMilli()
		f.sessionEvent("session.updated", s)
		reply(w, s.info)
	case "DELETE ":
		delete(f.sessions, id)
		f.sessionEvent("session.deleted", s)
		reply(w, true)
	case "POST message":
		f.prompt(w, r, s)
	case "POST fork":
		fork := f.newSession(s.info["title"].(string) + " (fork)")
		for _, message := range s.messages {
			// Forks have independent message and part identities.
			encoded, _ := json.Marshal(message)
			var copied object
			_ = json.Unmarshal(encoded, &copied)
			info := copied["info"].(object)
			info["sessionID"], info["id"] = fork.info["id"], f.id("msg")
			for _, value := range copied["parts"].([]any) {
				part := value.(object)
				part["sessionID"], part["messageID"], part["id"] = fork.info["id"], info["id"], f.id("prt")
			}
			fork.messages = append(fork.messages, copied)
		}
		reply(w, fork.info)
	case "POST abort":
		f.status(s, "idle")
		reply(w, true)
	case "POST command":
		value := body(w, r)
		if value == nil {
			return
		}
		if value["command"] != "fixture" {
			http.Error(w, "unknown command", http.StatusBadRequest)
			return
		}
		reply(w, f.addMessage(s, "assistant", fmt.Sprint("Fixture command: ", value["arguments"])))
	case "POST summarize":
		value := body(w, r)
		if value == nil {
			return
		}
		if value["providerID"] != "fixture" || value["modelID"] != "fixture-model" {
			http.Error(w, "summary requires the fixture model", http.StatusBadRequest)
			return
		}
		f.addMessage(s, "assistant", "Fixture context summary")
		reply(w, true)
	case "GET diff":
		reply(w, diffs)
	case "POST revert":
		value := body(w, r)
		if value == nil {
			return
		}
		for i, message := range s.messages {
			if message["info"].(object)["id"] == value["messageID"] {
				for _, removed := range s.messages[i:] {
					f.event("message.removed", object{"sessionID": id, "messageID": removed["info"].(object)["id"]})
				}
				s.messages = s.messages[:i]
				reply(w, s.info)
				return
			}
		}
		http.Error(w, "unknown message", http.StatusBadRequest)
	case "POST share":
		s.info["share"] = object{"url": "https://fixture.invalid/s/" + id}
		f.sessionEvent("session.updated", s)
		reply(w, s.info)
	case "DELETE share":
		delete(s.info, "share")
		f.sessionEvent("session.updated", s)
		reply(w, s.info)
	default:
		http.Error(w, "unhandled session route", http.StatusNotFound)
	}
}

func (f *fixture) status(s *session, status string) {
	s.busy = status == "busy"
	f.event("session.status", object{"sessionID": s.info["id"], "status": object{"type": status}})
}

func (f *fixture) addMessage(s *session, role, text string) object {
	sid, mid := s.info["id"], f.id("msg")
	info := object{"id": mid, "sessionID": sid, "role": role, "time": object{"created": time.Now().UnixMilli()}}
	if role == "assistant" {
		info["modelID"], info["providerID"], info["agent"] = "fixture-model", "fixture", "build"
	}
	part := object{"id": f.id("prt"), "messageID": mid, "sessionID": sid, "type": "text", "text": text}
	message := object{"info": info, "parts": []object{part}}
	s.messages = append(s.messages, message)
	f.event("message.updated", object{"sessionID": sid, "info": info})
	f.event("message.part.updated", object{"sessionID": sid, "part": part})
	return message
}

func (f *fixture) prompt(w http.ResponseWriter, r *http.Request, s *session) {
	value := body(w, r)
	if value == nil {
		return
	}
	var prompt string
	parts, _ := value["parts"].([]any)
	for _, value := range parts {
		if part, ok := value.(object); ok && part["type"] == "text" {
			prompt, _ = part["text"].(string)
		}
	}
	if prompt == "" {
		http.Error(w, "fixture expects a text prompt", http.StatusBadRequest)
		return
	}
	if prompt == "fixture request failure" {
		http.Error(w, "scripted fixture failure", http.StatusServiceUnavailable)
		return
	}
	sid := s.info["id"]
	if len(s.messages) == 0 {
		s.info["title"] = prompt
		f.sessionEvent("session.updated", s)
	}
	f.addMessage(s, "user", prompt)
	f.status(s, "busy")
	answer := f.addMessage(s, "assistant", "Fixture reply: ")
	part := answer["parts"].([]object)[0]
	delta := prompt
	if strings.HasPrefix(prompt, "verify picks") {
		model, _ := value["model"].(object)
		delta = fmt.Sprintf("%v/%v/%v/%v", model["providerID"], model["modelID"], value["variant"], value["agent"])
	}
	if prompt == "verify attachment" {
		expected := "data:text/plain;base64," + base64.StdEncoding.EncodeToString([]byte("Android E2E attachment\n"))
		attachments := 0
		for _, value := range parts {
			if part, ok := value.(object); ok && part["type"] == "file" && part["url"] == expected {
				attachments++
			}
		}
		delta = fmt.Sprintf("received %d fixture attachments", attachments)
	}
	if prompt == "Review fixture tools" {
		delta += "\n\n## Fixture markdown heading\n\n```kotlin\nprintln(42)\n```"
	}
	part["text"] = "Fixture reply: " + delta
	f.event("message.part.delta", object{
		"sessionID": sid, "messageID": part["messageID"], "partID": part["id"], "field": "text", "delta": delta,
	})
	switch {
	case prompt == "Terminal journey":
		f.addPart(s, answer, object{"type": "patch", "hash": "fixture", "files": []string{"README.md"}})
		f.status(s, "idle")
	case prompt == "Review fixture tools":
		child := f.newSession("Fixture child session")
		child.info["parentID"] = sid
		f.sessionEvent("session.updated", child)
		f.addMessage(child, "assistant", "Fixture child transcript")
		f.addTool(s, answer, "todowrite", object{"todos": []object{
			{"content": "Review Android fixture", "status": "completed"},
			{"content": "Write release notes", "status": "pending"},
		}}, nil)
		f.addTool(s, answer, "task", object{"description": "Inspect fixture", "subagent_type": "explore"},
			object{"sessionId": child.info["id"]})
		f.status(s, "idle")
	case strings.HasPrefix(prompt, "hold fixture"):
		// Wait for the Stop action to send /abort.
	case strings.HasPrefix(prompt, "ask permission"):
		id := f.id("permission")
		req := object{"id": id, "sessionID": sid, "permission": "Read fixture file",
			"patterns": []string{"README.md"}, "always": []string{"README.md"}}
		f.pending[id] = req
		f.event("permission.asked", req)
	case strings.HasPrefix(prompt, "ask question"):
		id := f.id("question")
		req := object{"id": id, "sessionID": sid, "questions": []object{{
			"question": "Choose a fixture colour", "header": "Colour", "custom": true,
			"options": []object{{"label": "Blue", "description": "A fixture choice"}, {"label": "Green"}},
		}}}
		f.pending[id] = req
		f.event("question.asked", req)
	default:
		f.status(s, "idle")
	}
	reply(w, answer)
}

func (f *fixture) addTool(s *session, message object, name string, input, metadata object) {
	f.addPart(s, message, object{
		"type": "tool", "callID": f.id("call"), "tool": name,
		"state": object{"status": "completed", "input": input, "metadata": metadata},
	})
}

func (f *fixture) addPart(s *session, message, part object) {
	sid, mid := s.info["id"], message["info"].(object)["id"]
	part["id"], part["messageID"], part["sessionID"] = f.id("prt"), mid, sid
	message["parts"] = append(message["parts"].([]object), part)
	f.event("message.part.updated", object{"sessionID": sid, "part": part})
}

func (f *fixture) answer(w http.ResponseWriter, r *http.Request, parts []string) {
	kind, id, action := parts[0], parts[1], parts[2]
	req := f.pending[id]
	if req == nil || !strings.HasPrefix(id, kind+"_") {
		http.Error(w, "unknown request", http.StatusNotFound)
		return
	}
	value := body(w, r)
	if value == nil {
		return
	}
	var response string
	event := kind + ".replied"
	switch kind + " " + action {
	case "permission reply":
		answer, _ := value["reply"].(string)
		if !slices.Contains([]string{"once", "always", "reject"}, answer) {
			http.Error(w, "invalid permission reply", http.StatusBadRequest)
			return
		}
		response = "Permission response: " + answer
	case "question reply":
		answers, _ := value["answers"].([]any)
		if len(answers) != 1 {
			http.Error(w, "expected one question answer group", http.StatusBadRequest)
			return
		}
		labels, _ := answers[0].([]any)
		if len(labels) != 1 {
			http.Error(w, "expected one selected answer", http.StatusBadRequest)
			return
		}
		response = fmt.Sprint("Question response: ", labels[0])
	case "question reject":
		event, response = "question.rejected", "Question skipped"
	default:
		http.Error(w, "unhandled interaction", http.StatusNotFound)
		return
	}
	delete(f.pending, id)
	s := f.sessions[req["sessionID"].(string)]
	f.event(event, object{"requestID": id, "sessionID": req["sessionID"]})
	f.addMessage(s, "assistant", response)
	f.status(s, "idle")
	reply(w, true)
}

func inProject(r *http.Request) bool {
	if dir := r.URL.Query().Get("directory"); dir != "" {
		return dir == directory
	}
	dir, err := url.PathUnescape(r.Header.Get("X-Opencode-Directory"))
	return err == nil && dir == directory
}

func (f *fixture) terminal(w http.ResponseWriter, r *http.Request, id string) {
	if r.URL.Query().Get("auth_token") != base64.StdEncoding.EncodeToString([]byte(username+":"+password)) {
		http.Error(w, "invalid PTY token", http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	ready := f.pty[id]
	f.mu.Unlock()
	if ready == nil || !inProject(r) {
		http.Error(w, "unknown PTY", http.StatusNotFound)
		return
	}
	socket, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = socket.CloseNow() }()
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	select {
	case <-ctx.Done():
		return
	case <-ready:
	}
	if err := socket.Write(ctx, websocket.MessageText, []byte("Fixture terminal ready\r\n")); err != nil {
		return
	}
	if err := socket.Write(ctx, websocket.MessageBinary, []byte("\x00{\"cursor\":24}")); err != nil {
		return
	}
	for {
		_, input, err := socket.Read(ctx)
		if err != nil {
			return
		}
		output := "Fixture echoed: " + strings.TrimSpace(string(input)) + "\r\n"
		if err := socket.Write(ctx, websocket.MessageText, []byte(output)); err != nil {
			return
		}
	}
}
