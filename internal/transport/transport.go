// Package transport owns the platform-local endpoint used by browser control.
//
// Unix uses an owner-only Unix-domain socket. Windows uses a named pipe whose
// default security descriptor is restricted to the current user. Callers pass
// the endpoint string through unchanged and never inspect its platform shape.
package transport
