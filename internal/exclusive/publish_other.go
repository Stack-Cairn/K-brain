//go:build !android

package exclusive

import "os"

func publish(temp, path string, link func(string, string) error, _ func(string) (os.FileInfo, error), _ func(string, string) error) error {
	return link(temp, path)
}
