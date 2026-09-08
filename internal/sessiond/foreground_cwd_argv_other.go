//go:build !linux

package sessiond

func foregroundCwdArgv(pid int) (cwd string, argv []string, ok bool) {
	return "", nil, false
}
