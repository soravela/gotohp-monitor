//go:build !linux

package catalog

import "os"

func fadviseSequential(_ *os.File) {}
func fadviseDontNeed(_ *os.File)   {}
