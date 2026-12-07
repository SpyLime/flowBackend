package main

import (
	"fmt"
	"log"
	"net/http"

	bolt "go.etcd.io/bbolt"
)

func main() {
	config := LoadConfig()
	if err := config.Validate(); err != nil {
		log.Fatalf("invalid config: %v", err)
	}

	db, err := bolt.Open(config.DBPath, 0666, nil)
	if err != nil {
		panic(fmt.Errorf("cannot open db %v", err))
	}
	defer db.Close()

	if err := migrateToMaps(db); err != nil {
		log.Fatalf("migrating to maps: %v", err)
	}

	addr := fmt.Sprintf(":%d", config.ServerPort)
	log.Fatal(http.ListenAndServe(addr, newServer(db, &AppClock{}, config)))
}
