package cli

import "runtime"

func runtimeGOOS() string {
	return runtime.GOOS
}
