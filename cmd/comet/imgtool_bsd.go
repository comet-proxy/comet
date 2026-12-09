//go:build unix && !linux

package main

import "os"

var imgToolMemLimit = ""

func growPipe(*os.File) {}
