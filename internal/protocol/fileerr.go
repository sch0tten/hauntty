package protocol

import "strings"

// The error_code of a pull or guest-pull that met one of two errnos on the
// file itself. Any other failure carries neither, and says nothing about
// whether the file is there.
const (
	ErrFileAbsent = "file_absent" // ENOENT: nothing is at the path
	ErrFileDenied = "file_denied" // EACCES or EPERM: the account may not read it
)

// AgentOpenErrno is the class of qemu-guest-agent's error for opening path
// to read it: ErrFileAbsent, ErrFileDenied, or "" for any other text. The
// agent has no field for the errno. Its message is a fixed form that ends
// with the errno's text, and only that whole ending, with this path in it,
// is taken: "no such file" elsewhere in an error is about something else.
func AgentOpenErrno(path, text string) string {
	open := "failed to open file '" + path + "' (mode: 'r'): "
	i := strings.LastIndex(text, open)
	if i < 0 {
		return ""
	}
	return errnoText(text[i+len(open):])
}

// HostPullErrno is the same for a host's daemon that sends no code with a
// failed pull: the whole message is the failed call, the path and the errno.
func HostPullErrno(path, text string) string {
	for _, call := range []string{"stat ", "open "} {
		if rest, ok := strings.CutPrefix(text, call+path+": "); ok {
			return errnoText(rest)
		}
	}
	return ""
}

func errnoText(s string) string {
	switch strings.ToLower(s) {
	case "no such file or directory":
		return ErrFileAbsent
	case "permission denied", "operation not permitted":
		return ErrFileDenied
	}
	return ""
}
