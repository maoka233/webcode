//go:build !darwin

package deploy

import "errors"

func hostUnits(s *State, r Runtime) ([]unitSpec, error) {
	return nil, errors.New("this installer currently hosts LaunchAgents on macOS only")
}

func writeUnit(u unitSpec) error { return errors.New("LaunchAgents are macOS only") }
func loadUnit(string) error      { return errors.New("LaunchAgents are macOS only") }
func unloadUnit(string) error    { return errors.New("LaunchAgents are macOS only") }
