//go:build !linux && !darwin

package main

import "errors"

func publishFilesV2Directory(incoming, output string, replace bool) error {
	return errors.New("directory download requires atomic directory rename support on this platform")
}
