package main

import (
	"log"

	"github.com/aegis/aegis/internal/storage"
)

func main() {
	config, err := storage.ConfigFromEnv()
	if err != nil {
		log.Fatal(err)
	}
	if err := storage.RunWithSignals(config); err != nil {
		log.Fatal(err)
	}
}
