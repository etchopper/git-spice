package git

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"iter"
	"os/exec"
	"strings"
)

// ListRemotes returns a list of remotes for the repository.
func (r *Repository) ListRemotes(ctx context.Context) ([]string, error) {
	cmd := r.gitCmd(ctx, "remote")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("pipe stdout: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start: %w", err)
	}

	var remotes []string
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		remotes = append(remotes, scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan: %w", err)
	}

	if err := cmd.Wait(); err != nil {
		return nil, fmt.Errorf("git remote: %w", err)
	}

	return remotes, nil
}

// RemoteURL reports the URL of a known Git remote.
func (r *Repository) RemoteURL(ctx context.Context, remote string) (string, error) {
	url, err := r.gitCmd(ctx, "remote", "get-url", remote).OutputChomp()
	if err != nil {
		return "", fmt.Errorf("remote get-url: %w", err)
	}
	return url, nil
}

// RemoteResolvedURL reports the resolved URL of a known Git remote.
// This expands SSH config aliases to their actual hostnames.
// For example, if your SSH config maps "github" to "github.com",
// a URL like "github:owner/repo.git" will be resolved to
// "git@github.com:owner/repo.git".
func (r *Repository) RemoteResolvedURL(ctx context.Context, remote string) (string, error) {
	remoteURL, err := r.RemoteURL(ctx, remote)
	if err != nil {
		return "", err
	}

	// Try to resolve SSH config aliases for URLs without a protocol
	// that contain a colon (potential SSH shorthand or alias).
	if !strings.Contains(remoteURL, "://") && strings.Contains(remoteURL, ":") {
		resolved, err := resolveSSHConfigURL(ctx, remoteURL)
		if err == nil {
			return resolved, nil
		}
		// If resolution fails, fall back to original URL.
	}

	return remoteURL, nil
}

// resolveSSHConfigURL attempts to resolve SSH config aliases in a URL.
// It handles URLs like "github:owner/repo.git" where "github" is an SSH config alias.
func resolveSSHConfigURL(ctx context.Context, rawURL string) (string, error) {
	// Parse the URL to extract the host part.
	// Format can be:
	//   - user@host:path (SCP-style with user)
	//   - host:path (SSH config alias)
	var user, host string
	before, after, hasColon := strings.Cut(rawURL, ":")
	if !hasColon {
		return "", fmt.Errorf("no colon in URL")
	}

	// Check if there's a user@ prefix.
	if strings.Contains(before, "@") {
		userPart, hostPart, _ := strings.Cut(before, "@")
		user = userPart
		host = hostPart
	} else {
		host = before
	}

	// Use ssh -G to resolve the hostname from SSH config.
	cmd := exec.CommandContext(ctx, "ssh", "-G", host)
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("ssh -G: %w", err)
	}

	// Parse the output to find the hostname line.
	scanner := bufio.NewScanner(bytes.NewReader(output))
	var resolvedHost string
	var resolvedUser string
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "hostname ") {
			resolvedHost = strings.TrimSpace(strings.TrimPrefix(line, "hostname"))
		}
		if strings.HasPrefix(line, "user ") && user == "" {
			resolvedUser = strings.TrimSpace(strings.TrimPrefix(line, "user"))
		}
	}

	if resolvedHost == "" {
		return "", fmt.Errorf("no hostname found in ssh -G output")
	}

	// If the resolved host is the same as the original, no alias was used.
	if resolvedHost == host {
		return rawURL, nil
	}

	// Construct the resolved URL.
	finalUser := user
	if finalUser == "" {
		finalUser = resolvedUser
	}
	if finalUser != "" {
		return fmt.Sprintf("%s@%s:%s", finalUser, resolvedHost, after), nil
	}
	return fmt.Sprintf("%s:%s", resolvedHost, after), nil
}

// RemoteDefaultBranch reports the default branch of a remote.
// The remote must be known to the repository.
func (r *Repository) RemoteDefaultBranch(ctx context.Context, remote string) (string, error) {
	ref, err := r.gitCmd(
		ctx, "symbolic-ref", "--short", "refs/remotes/"+remote+"/HEAD").
		OutputChomp()
	if err != nil {
		return "", fmt.Errorf("symbolic-ref: %w", err)
	}

	ref = strings.TrimPrefix(ref, remote+"/")
	return ref, nil
}

// RemoteFetchRefspecs returns the fetch refspecs for a remote.
// That is, the refspecs used when fetching from the remote.
// Example:
//
//	+refs/heads/*:refs/remotes/origin/*
func (r *Repository) RemoteFetchRefspecs(ctx context.Context, remote string) ([]Refspec, error) {
	output, err := r.gitCmd(
		ctx, "config", "--get-all", "remote."+remote+".fetch").
		OutputChomp()
	if err != nil {
		return nil, fmt.Errorf("config get-all remote.%s.fetch: %w", remote, err)
	}

	var refspecs []Refspec
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		refspecs = append(refspecs, Refspec(line))
	}

	return refspecs, nil
}

// RemoteRef is a reference in a remote Git repository.
type RemoteRef struct {
	// Name is the full name of the reference.
	// For example "refs/heads/main".
	Name string

	// Hash is the Git object hash that the reference points to.
	Hash Hash
}

// ListRemoteRefsOptions control the behavior of ListRemoteRefs.
type ListRemoteRefsOptions struct {
	// Heads filters the references to only those under refs/heads.
	Heads bool

	// Patterns specifies additional filters on the reference names.
	Patterns []string
}

// ListRemoteRefs lists references in a remote Git repository
// that match the given options.
func (r *Repository) ListRemoteRefs(
	ctx context.Context, remote string, opts *ListRemoteRefsOptions,
) iter.Seq2[RemoteRef, error] {
	if opts == nil {
		opts = &ListRemoteRefsOptions{}
	}

	args := []string{"--quiet"}
	if opts.Heads {
		args = append(args, "--heads")
	}
	args = append(args, remote)
	args = append(args, opts.Patterns...)

	return func(yield func(RemoteRef, error) bool) {
		cmd := r.gitCmd(ctx, "ls-remote", args...)

		for bs, err := range cmd.Lines() {
			if err != nil {
				yield(RemoteRef{}, fmt.Errorf("git ls-remote: %w", err))
				return
			}

			// Each line is in the form:
			//
			//	<hash> TAB <ref>
			oid, ref, ok := bytes.Cut(bs, []byte{'\t'})
			if !ok {
				r.log.Warn("Bad ls-remote output", "line", string(bs), "error", "missing a tab")
				continue
			}

			if !yield(RemoteRef{
				Name: string(ref),
				Hash: Hash(oid),
			}, nil) {
				return
			}
		}
	}
}
