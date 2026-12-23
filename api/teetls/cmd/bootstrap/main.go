// Command bootstrap runs offline before PostgreSQL or the relay starts.
package main

import (
	"log"

	"github.com/0glabs/0g-serving-broker/teetls/internal/credentials"
)

func main() {
	if err := credentials.Seed("/state"); err != nil {
		log.Fatal(err)
	}
}
