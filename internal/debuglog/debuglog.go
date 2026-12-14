package debuglog

import (
	"log"
	"os"
)

func Printf(format string, args ...any) {
	if os.Getenv("DEBUG") == "1" {
		log.Printf("[debug] "+format, args...)
	}
}