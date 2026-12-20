//go:build !linux

package transfer

import "os"

func fadviseSequential(_ *os.File) {}
func fadviseDontNeed(_ *os.File)   {}
