//go:build !darwin

package hostos

// Disclaim does nothing: only macOS ties the cameras' and the microphone's
// permission to the app that started a process.
func Disclaim() {}
