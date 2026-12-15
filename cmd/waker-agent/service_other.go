//go:build !windows

package main

func runAsWindowsService(string, int, string) (bool, error) {
	return false, nil
}

func isWindowsElevated() bool {
	return false
}

func elevateWindows(string, []string) error {
	return nil
}

func suspendWindows() error {
	return nil
}
