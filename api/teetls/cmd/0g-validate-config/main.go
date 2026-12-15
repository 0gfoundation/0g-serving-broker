package main

import (
	app "github.com/0glabs/0g-serving-broker/inference/cmd/validateconfig"
	"github.com/0glabs/0g-serving-broker/teetls/profile"
)

func main() {
	profile.Enable()
	app.Main()
}
