//go:build !darwin && !linux && !windows

package main

import "errors"

var errNoService = errors.New("bacon service is not available on this system")

func (s *service) install() error           { return errNoService }
func (s *service) uninstall() error         { return errNoService }
func (s *service) installed() (bool, error) { return false, nil }
