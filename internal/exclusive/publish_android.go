package exclusive

import "os"

// SELinux denies apps hard links.
func publish(temp, path string, _ func(string, string) error, lstat func(string) (os.FileInfo, error), rename func(string, string) error) error {
	return renameAbsent(temp, path, lstat, rename)
}
