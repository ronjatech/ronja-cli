//go:build !linux && !windows

package outpost

import "errors"

var errUnsupported = errors.New("ronja-outpost runs as a service on Linux and Windows only")

type unsupportedService struct{}

func osService() service { return unsupportedService{} }

func requireAdmin() error { return errUnsupported }

func claimDataDir(string) (string, error) { return "", errUnsupported }

func (unsupportedService) prepare(Paths) error { return errUnsupported }
func (unsupportedService) owners() (*fileOwner, *fileOwner, error) {
	return nil, nil, errUnsupported
}
func (unsupportedService) start() error       { return errUnsupported }
func (unsupportedService) stop() error        { return errUnsupported }
func (unsupportedService) remove(Paths) error { return errUnsupported }
func (unsupportedService) state() string      { return "not supported on this system" }
