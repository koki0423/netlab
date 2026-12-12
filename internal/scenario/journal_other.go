//go:build !linux

package scenario

func syncScenarioDirectory(string) error { return nil }
