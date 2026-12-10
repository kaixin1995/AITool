//go:build !windows || headless_server

package main

func runPlatformApp(opts appLaunchOptions) int {
	return runHeadless(opts)
}
