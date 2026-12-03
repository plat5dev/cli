//go:build !unix

package auth

func lockFile(string) (func(), error) {
	return func() {}, nil
}
