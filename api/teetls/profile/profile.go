// Package profile opts the dedicated TeeTLS executables into the shared media
// schema. Enabling it does not install a proxy or require inference credentials.
package profile

import "github.com/0glabs/0g-serving-broker/inference/config"

func Enable() { config.EnableRoutedMedia() }
