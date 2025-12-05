package main

import (
	"bytes"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/knusbaum/go9p/fs"
	"github.com/knusbaum/go9p/proto"
)

// Global interaction log
var interactionLog = &Log{entries: make([]LogEntry, 0, 100)}

// LogEntry represents a single interaction
type LogEntry struct {
	Time     time.Time
	Prompt   string
	Response string
}

// Log maintains interaction history
type Log struct {
	entries []LogEntry
	mu      sync.RWMutex
}

func (l *Log) Add(prompt, response string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, LogEntry{
		Time:     time.Now(),
		Prompt:   prompt,
		Response: response,
	})
	// Keep last 100 entries
	if len(l.entries) > 100 {
		l.entries = l.entries[1:]
	}
}

func (l *Log) String() string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	var buf bytes.Buffer
	for _, e := range l.entries {
		fmt.Fprintf(&buf, "[%s]\n> %s\n%s\n\n",
			e.Time.Format("15:04:05"),
			e.Prompt,
			e.Response)
	}
	return buf.String()
}

// ChatManager manages stateful chat sessions
type ChatManager struct {
	fsys     *fs.FS
	claude   *Claude
	sessions map[string]*ChatSession
	chatDir  *fs.StaticDir
	mu       sync.Mutex
}

func NewChatManager(fsys *fs.FS, claude *Claude, chatDir *fs.StaticDir) *ChatManager {
	return &ChatManager{
		fsys:     fsys,
		claude:   claude,
		sessions: make(map[string]*ChatSession),
		chatDir:  chatDir,
	}
}

// ChatSession represents a stateful conversation
type ChatSession struct {
	id       string
	history  []string // alternating user/assistant messages
	claude   *Claude
	mu       sync.Mutex
}

func (cm *ChatManager) NewSession() string {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	id := fmt.Sprintf("%d", time.Now().UnixNano()%100000)
	session := &ChatSession{
		id:      id,
		history: make([]string, 0),
		claude:  cm.claude,
	}
	cm.sessions[id] = session

	// Create session directory
	sessionDir := fs.NewStaticDir(cm.fsys.NewStat(id, "ai", "ai", 0755))
	cm.chatDir.AddChild(sessionDir)

	// Add prompt file (write to send message)
	promptFile := NewChatFile(cm.fsys.NewStat("prompt", "ai", "ai", 0666), session)
	sessionDir.AddChild(promptFile)

	// Add history file (read conversation history)
	historyFile := NewHistoryFile(cm.fsys.NewStat("history", "ai", "ai", 0444), session)
	sessionDir.AddChild(historyFile)

	return id
}

// BuildFS creates the AI filesystem structure
func BuildFS(claude *Claude) *fs.FS {
	fsys, root := fs.NewFS("ai", "ai", 0755)

	// /claude directory
	claudeDir := fs.NewStaticDir(fsys.NewStat("claude", "ai", "ai", 0755))
	root.AddChild(claudeDir)

	// /claude/ask - write prompt, read response (stateless)
	askFile := NewAIFile(fsys.NewStat("ask", "ai", "ai", 0666), claude, false)
	claudeDir.AddChild(askFile)

	// /claude/stream - streaming responses
	streamFile := NewAIFile(fsys.NewStat("stream", "ai", "ai", 0666), claude, true)
	claudeDir.AddChild(streamFile)

	// /claude/config directory
	configDir := fs.NewStaticDir(fsys.NewStat("config", "ai", "ai", 0755))
	claudeDir.AddChild(configDir)

	// /claude/config/model
	modelFile := NewConfigFile(fsys.NewStat("model", "ai", "ai", 0666), &claude.Model)
	configDir.AddChild(modelFile)

	// /claude/config/system
	systemFile := NewConfigFile(fsys.NewStat("system", "ai", "ai", 0666), &claude.System)
	configDir.AddChild(systemFile)

	// /claude/chat directory for stateful sessions
	chatDir := fs.NewStaticDir(fsys.NewStat("chat", "ai", "ai", 0755))
	claudeDir.AddChild(chatDir)

	// /claude/chat/new - write to create new session, returns session ID
	chatManager := NewChatManager(fsys, claude, chatDir)
	newSessionFile := NewNewSessionFile(fsys.NewStat("new", "ai", "ai", 0666), chatManager)
	chatDir.AddChild(newSessionFile)

	// /claude/log - read interaction history
	logFile := NewLogFile(fsys.NewStat("log", "ai", "ai", 0444))
	claudeDir.AddChild(logFile)

	return fsys
}

// AIFile handles AI interactions
type AIFile struct {
	fs.BaseFile
	claude    *Claude
	streaming bool
	prompt    bytes.Buffer
	response  bytes.Buffer
	stream    io.ReadCloser
	mu        sync.Mutex
}

func NewAIFile(stat *proto.Stat, claude *Claude, streaming bool) *AIFile {
	return &AIFile{
		BaseFile:  *fs.NewBaseFile(stat),
		claude:    claude,
		streaming: streaming,
	}
}

func (f *AIFile) Open(fid uint64, omode proto.Mode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prompt.Reset()
	f.response.Reset()
	if f.stream != nil {
		f.stream.Close()
		f.stream = nil
	}
	return nil
}

func (f *AIFile) Read(fid uint64, offset uint64, count uint64) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.streaming {
		return f.readStreaming(count)
	}
	return f.readBlocking(count)
}

func (f *AIFile) readBlocking(count uint64) ([]byte, error) {
	// Execute prompt if we have one and no response yet
	if f.prompt.Len() > 0 && f.response.Len() == 0 {
		prompt := f.prompt.String()
		resp, err := f.claude.Ask(prompt)
		if err != nil {
			return nil, err
		}
		f.response.WriteString(resp)
		f.prompt.Reset()
		// Log the interaction
		interactionLog.Add(prompt, resp)
	}

	buf := make([]byte, count)
	n, err := f.response.Read(buf)
	if err == io.EOF {
		return buf[:n], nil
	}
	return buf[:n], err
}

func (f *AIFile) readStreaming(count uint64) ([]byte, error) {
	// Start stream if we have a prompt
	if f.prompt.Len() > 0 && f.stream == nil {
		stream, err := f.claude.Stream(f.prompt.String())
		if err != nil {
			return nil, err
		}
		f.stream = stream
		f.prompt.Reset()
	}

	if f.stream == nil {
		return nil, nil
	}

	buf := make([]byte, count)
	n, err := f.stream.Read(buf)
	if err == io.EOF {
		f.stream.Close()
		f.stream = nil
		return buf[:n], nil
	}
	return buf[:n], err
}

func (f *AIFile) Write(fid uint64, offset uint64, data []byte) (uint32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	// Reset state on new write
	f.response.Reset()
	if f.stream != nil {
		f.stream.Close()
		f.stream = nil
	}

	n, err := f.prompt.Write(data)
	return uint32(n), err
}

func (f *AIFile) Close(fid uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stream != nil {
		f.stream.Close()
		f.stream = nil
	}
	return nil
}

// ConfigFile provides read/write access to a string config value
type ConfigFile struct {
	fs.BaseFile
	value *string
	mu    sync.Mutex
}

func NewConfigFile(stat *proto.Stat, value *string) *ConfigFile {
	return &ConfigFile{
		BaseFile: *fs.NewBaseFile(stat),
		value:    value,
	}
}

func (f *ConfigFile) Open(fid uint64, omode proto.Mode) error {
	return nil
}

func (f *ConfigFile) Read(fid uint64, offset uint64, count uint64) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	data := []byte(*f.value + "\n")
	if offset >= uint64(len(data)) {
		return nil, nil
	}
	end := offset + count
	if end > uint64(len(data)) {
		end = uint64(len(data))
	}
	return data[offset:end], nil
}

func (f *ConfigFile) Write(fid uint64, offset uint64, data []byte) (uint32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	// Trim newline if present
	s := string(bytes.TrimSpace(data))
	*f.value = s
	return uint32(len(data)), nil
}

func (f *ConfigFile) Close(fid uint64) error {
	return nil
}

// LogFile provides read-only access to interaction history
type LogFile struct {
	fs.BaseFile
}

func NewLogFile(stat *proto.Stat) *LogFile {
	return &LogFile{BaseFile: *fs.NewBaseFile(stat)}
}

func (f *LogFile) Open(fid uint64, omode proto.Mode) error {
	return nil
}

func (f *LogFile) Read(fid uint64, offset uint64, count uint64) ([]byte, error) {
	data := []byte(interactionLog.String())
	if offset >= uint64(len(data)) {
		return nil, nil
	}
	end := offset + count
	if end > uint64(len(data)) {
		end = uint64(len(data))
	}
	return data[offset:end], nil
}

func (f *LogFile) Close(fid uint64) error {
	return nil
}

// NewSessionFile creates new chat sessions
type NewSessionFile struct {
	fs.BaseFile
	manager  *ChatManager
	lastID   string
	mu       sync.Mutex
}

func NewNewSessionFile(stat *proto.Stat, manager *ChatManager) *NewSessionFile {
	return &NewSessionFile{
		BaseFile: *fs.NewBaseFile(stat),
		manager:  manager,
	}
}

func (f *NewSessionFile) Open(fid uint64, omode proto.Mode) error {
	return nil
}

func (f *NewSessionFile) Write(fid uint64, offset uint64, data []byte) (uint32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastID = f.manager.NewSession()
	return uint32(len(data)), nil
}

func (f *NewSessionFile) Read(fid uint64, offset uint64, count uint64) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.lastID == "" {
		return []byte("write anything to create a new session\n"), nil
	}
	data := []byte(f.lastID + "\n")
	if offset >= uint64(len(data)) {
		return nil, nil
	}
	end := offset + count
	if end > uint64(len(data)) {
		end = uint64(len(data))
	}
	return data[offset:end], nil
}

func (f *NewSessionFile) Close(fid uint64) error {
	return nil
}

// ChatFile handles stateful chat interactions
type ChatFile struct {
	fs.BaseFile
	session  *ChatSession
	response bytes.Buffer
	mu       sync.Mutex
}

func NewChatFile(stat *proto.Stat, session *ChatSession) *ChatFile {
	return &ChatFile{
		BaseFile: *fs.NewBaseFile(stat),
		session:  session,
	}
}

func (f *ChatFile) Open(fid uint64, omode proto.Mode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.response.Reset()
	return nil
}

func (f *ChatFile) Write(fid uint64, offset uint64, data []byte) (uint32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	prompt := string(bytes.TrimSpace(data))
	f.session.mu.Lock()
	f.session.history = append(f.session.history, "User: "+prompt)
	f.session.mu.Unlock()

	// Build context from history
	context := ""
	f.session.mu.Lock()
	for _, msg := range f.session.history {
		context += msg + "\n"
	}
	f.session.mu.Unlock()

	// Ask with context
	resp, err := f.session.claude.Ask(context)
	if err != nil {
		return 0, err
	}

	f.session.mu.Lock()
	f.session.history = append(f.session.history, "Assistant: "+resp)
	f.session.mu.Unlock()

	f.response.Reset()
	f.response.WriteString(resp)

	// Log interaction
	interactionLog.Add(prompt, resp)

	return uint32(len(data)), nil
}

func (f *ChatFile) Read(fid uint64, offset uint64, count uint64) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	buf := make([]byte, count)
	n, err := f.response.Read(buf)
	if err == io.EOF {
		return buf[:n], nil
	}
	return buf[:n], err
}

func (f *ChatFile) Close(fid uint64) error {
	return nil
}

// HistoryFile provides read access to chat session history
type HistoryFile struct {
	fs.BaseFile
	session *ChatSession
}

func NewHistoryFile(stat *proto.Stat, session *ChatSession) *HistoryFile {
	return &HistoryFile{
		BaseFile: *fs.NewBaseFile(stat),
		session:  session,
	}
}

func (f *HistoryFile) Open(fid uint64, omode proto.Mode) error {
	return nil
}

func (f *HistoryFile) Read(fid uint64, offset uint64, count uint64) ([]byte, error) {
	f.session.mu.Lock()
	var buf bytes.Buffer
	for _, msg := range f.session.history {
		buf.WriteString(msg)
		buf.WriteString("\n")
	}
	f.session.mu.Unlock()

	data := buf.Bytes()
	if offset >= uint64(len(data)) {
		return nil, nil
	}
	end := offset + count
	if end > uint64(len(data)) {
		end = uint64(len(data))
	}
	return data[offset:end], nil
}

func (f *HistoryFile) Close(fid uint64) error {
	return nil
}
