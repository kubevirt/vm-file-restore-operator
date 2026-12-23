package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	// exitCodeHelperMissingLinux is the bash exit code for "command not found".
	exitCodeHelperMissingLinux = 127
	// exitCodeHelperMissingWindows is the cmd.exe exit code for "command not recognized".
	exitCodeHelperMissingWindows = 9009
)

// exitStatuser is satisfied by *ssh.ExitError and test stubs.
type exitStatuser interface {
	ExitStatus() int
}

// IsHelperMissingError returns true if err indicates the guest restore helper
// was not found (exit 127 on Linux/bash, 9009 on Windows/cmd.exe).
// This is a user configuration issue, not a software bug.
func IsHelperMissingError(err error) bool {
	var e exitStatuser
	if errors.As(err, &e) {
		s := e.ExitStatus()
		return s == exitCodeHelperMissingLinux || s == exitCodeHelperMissingWindows
	}
	return false
}

// SSHClient wraps an SSH connection for executing remote commands.
type SSHClient struct {
	client *ssh.Client
}

// ConnectSSH establishes an SSH connection to the specified IP using the provided private key.
// Validates inputs to prevent panics.
func ConnectSSH(ip string, privateKey []byte) (*SSHClient, error) {
	// Validate inputs
	if ip == "" {
		return nil, fmt.Errorf("IP address cannot be empty")
	}
	if len(privateKey) == 0 {
		return nil, fmt.Errorf("private key cannot be empty")
	}

	// Parse the private key
	signer, err := ssh.ParsePrivateKey(privateKey)
	if err != nil {
		return nil, fmt.Errorf("failed to parse private key: %w", err)
	}

	// Create SSH client configuration
	config := &ssh.ClientConfig{
		User: "filerestore",
		Auth: []ssh.AuthMethod{
			ssh.PublicKeys(signer),
		},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), // VMs can be recreated with same IP
		Timeout:         10 * time.Second,
		// FIPS 140-2 compliant algorithms only
		Config: ssh.Config{
			KeyExchanges: []string{
				"ecdh-sha2-nistp256",
				"ecdh-sha2-nistp384",
				"ecdh-sha2-nistp521",
				"diffie-hellman-group14-sha256",
			},
			Ciphers: []string{
				"aes128-gcm@openssh.com",
				"aes256-gcm@openssh.com",
				"aes128-ctr",
				"aes192-ctr",
				"aes256-ctr",
			},
			MACs: []string{
				"hmac-sha2-256-etm@openssh.com",
				"hmac-sha2-256",
				"hmac-sha2-512-etm@openssh.com",
				"hmac-sha2-512",
			},
		},
	}

	// Dial the SSH connection
	addr := net.JoinHostPort(ip, "22")
	client, err := ssh.Dial("tcp", addr, config)
	if err != nil {
		return nil, fmt.Errorf("failed to dial SSH: %w", err)
	}

	return &SSHClient{client: client}, nil
}

// RunCommand executes a command via SSH and returns stdout, stderr, and error.
// The command execution respects the provided context for cancellation and timeout.
// If the context is cancelled, the session is closed and ctx.Err() is returned.
// Partial stdout/stderr output captured before cancellation is still returned.
func (c *SSHClient) RunCommand(ctx context.Context, command string) (string, string, error) {
	session, err := c.client.NewSession()
	if err != nil {
		return "", "", fmt.Errorf("failed to create session: %w", err)
	}
	defer session.Close() //nolint:errcheck // Closing in defer is idiomatic

	var stdoutBuf, stderrBuf bytes.Buffer
	session.Stdout = &stdoutBuf
	session.Stderr = &stderrBuf

	// Run command in goroutine to support context cancellation
	done := make(chan struct{})
	var commandErr error
	go func() {
		commandErr = session.Run(command)
		close(done)
	}()

	select {
	case <-ctx.Done():
		// Context cancelled or timed out (issue #14)
		// Try to signal the remote process before terminating
		_ = session.Signal(ssh.SIGTERM)
		// Brief grace period for cleanup
		select {
		case <-time.After(200 * time.Millisecond):
		case <-done:
		}
		// Note: defer will close session, which terminates the goroutine
		// Return partial output for debugging
		return stdoutBuf.String(), stderrBuf.String(), fmt.Errorf("command cancelled: %w", ctx.Err())
	case <-done:
		return stdoutBuf.String(), stderrBuf.String(), commandErr
	}
}

// Close closes the SSH connection.
func (c *SSHClient) Close() error {
	return c.client.Close()
}

// quoteLinuxPath wraps a path in single quotes only when it contains characters
// that xargs treats as special (whitespace, quotes, backslash).
// Paths without such characters are returned unquoted for compatibility with
// guest helpers that pre-date quoted-argument support.
// Single-quote encoding is used because xargs does not reliably handle \"
// or \\ inside double-quoted strings on all GNU xargs versions. Inside single
// quotes every character is literal; ' itself is escaped by ending the quoted
// segment, emitting \', and reopening.
func quoteLinuxPath(path string) string {
	if !strings.ContainsAny(path, " \t\n\"'\\") {
		return path
	}
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

// BuildSSHCommand constructs the restore command to execute on the guest VM.
// If sourcePath is empty, manual mode is assumed (no automatic restore).
// Panics if volumeName or mountPath are empty (caller error).
func BuildSSHCommand(osType, volumeName, mountPath, sourcePath string) string {
	if volumeName == "" {
		panic("BuildSSHCommand called with empty volumeName")
	}
	if mountPath == "" {
		panic("BuildSSHCommand called with empty mountPath")
	}

	scriptPath := GetHelperScriptPath(osType)

	// Strip trailing slashes/backslashes to prevent quoting issues
	mountPath = strings.TrimRight(mountPath, `/\`)
	sourcePath = strings.TrimRight(sourcePath, `/\`)

	var cmd string
	if osType == osTypeWindows {
		// Windows: quote mount-path and source-path
		if sourcePath != "" {
			cmd = fmt.Sprintf(`%s restore --serial %s --mount-path "%s" --source-path "%s"`,
				scriptPath, volumeName, mountPath, sourcePath)
		} else {
			cmd = fmt.Sprintf(`%s restore --serial %s --mount-path "%s"`,
				scriptPath, volumeName, mountPath)
		}
	} else {
		// Linux: script handles sudo internally (see filerestore.sh)
		if sourcePath != "" {
			cmd = fmt.Sprintf(`%s restore --serial %s --mount-path %s --source-path %s`,
				scriptPath, volumeName, quoteLinuxPath(mountPath), quoteLinuxPath(sourcePath))
		} else {
			cmd = fmt.Sprintf(`%s restore --serial %s --mount-path %s`,
				scriptPath, volumeName, quoteLinuxPath(mountPath))
		}
	}

	return cmd
}

// BuildCleanupCommand constructs the cleanup command to execute on the guest VM.
// Panics if mountPath is empty (caller error).
func BuildCleanupCommand(osType, mountPath string) string {
	if mountPath == "" {
		panic("BuildCleanupCommand called with empty mountPath")
	}

	scriptPath := GetHelperScriptPath(osType)

	var cmd string
	if osType == osTypeWindows {
		// Windows: quote mount-path
		cmd = fmt.Sprintf(`%s cleanup --mount-path "%s"`, scriptPath, mountPath)
	} else {
		// Linux: script handles sudo internally (see filerestore.sh)
		cmd = fmt.Sprintf(`%s cleanup --mount-path %s`, scriptPath, quoteLinuxPath(mountPath))
	}

	return cmd
}

// TruncateOutput limits the output to the last maxLines lines.
// This helps keep error messages manageable in logs and events.
func TruncateOutput(output string, maxLines int) string {
	if output == "" {
		return ""
	}

	lines := strings.Split(output, "\n")
	if len(lines) <= maxLines {
		return output
	}

	// Return last maxLines lines
	truncated := lines[len(lines)-maxLines:]
	return strings.Join(truncated, "\n")
}
