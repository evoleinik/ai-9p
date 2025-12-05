package main

import (
	"bufio"
	"bytes"
	"io"
	"os/exec"
	"sync"
)

// Claude wraps the Claude CLI for AI interactions
type Claude struct {
	Model  string
	System string
	mu     sync.Mutex
}

// NewClaude creates a new Claude wrapper with defaults
func NewClaude() *Claude {
	return &Claude{
		Model:  "claude-sonnet-4-20250514",
		System: "",
	}
}

// Ask sends a prompt and returns the full response (blocking)
func (c *Claude) Ask(prompt string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	args := []string{"-p", prompt}
	if c.System != "" {
		args = append(args, "--system-prompt", c.System)
	}

	cmd := exec.Command("claude", args...)
	out, err := cmd.Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return "", &ClaudeError{string(exitErr.Stderr)}
		}
		return "", err
	}
	return string(out), nil
}

// Stream sends a prompt and returns a reader for streaming response
func (c *Claude) Stream(prompt string) (io.ReadCloser, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	args := []string{"-p", prompt}
	if c.System != "" {
		args = append(args, "--system-prompt", c.System)
	}

	cmd := exec.Command("claude", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}

	if err := cmd.Start(); err != nil {
		return nil, err
	}

	return &streamReader{
		reader: bufio.NewReader(stdout),
		cmd:    cmd,
	}, nil
}

// streamReader wraps stdout and waits for command completion on close
type streamReader struct {
	reader *bufio.Reader
	cmd    *exec.Cmd
}

func (s *streamReader) Read(p []byte) (int, error) {
	return s.reader.Read(p)
}

func (s *streamReader) Close() error {
	return s.cmd.Wait()
}

// ClaudeError represents an error from Claude CLI
type ClaudeError struct {
	Message string
}

func (e *ClaudeError) Error() string {
	return e.Message
}

// AskFile is a virtual file that accepts writes and returns response on read
type AskFile struct {
	claude   *Claude
	prompt   bytes.Buffer
	response bytes.Buffer
	mu       sync.Mutex
}

func NewAskFile(claude *Claude) *AskFile {
	return &AskFile{claude: claude}
}

func (f *AskFile) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.response.Reset() // clear previous response
	return f.prompt.Write(p)
}

func (f *AskFile) Read(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	// If we have a pending prompt, execute it first
	if f.prompt.Len() > 0 {
		resp, err := f.claude.Ask(f.prompt.String())
		if err != nil {
			return 0, err
		}
		f.response.WriteString(resp)
		f.prompt.Reset()
	}

	return f.response.Read(p)
}

// StreamFile provides streaming responses
type StreamFile struct {
	claude *Claude
	prompt bytes.Buffer
	stream io.ReadCloser
	mu     sync.Mutex
}

func NewStreamFile(claude *Claude) *StreamFile {
	return &StreamFile{claude: claude}
}

func (f *StreamFile) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	// Close any existing stream
	if f.stream != nil {
		f.stream.Close()
		f.stream = nil
	}

	return f.prompt.Write(p)
}

func (f *StreamFile) Read(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	// Start streaming if we have a prompt
	if f.prompt.Len() > 0 && f.stream == nil {
		stream, err := f.claude.Stream(f.prompt.String())
		if err != nil {
			return 0, err
		}
		f.stream = stream
		f.prompt.Reset()
	}

	if f.stream == nil {
		return 0, io.EOF
	}

	return f.stream.Read(p)
}
