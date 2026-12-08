package graph

import (
	"os"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

func TestMain(m *testing.M) {
	os.Chdir("../..")
	f, _ := os.OpenFile("fusefs_tests.log", os.O_TRUNC|os.O_CREATE|os.O_RDWR, 0644)
	zerolog.SetGlobalLevel(zerolog.TraceLevel)
	log.Logger = log.Output(zerolog.ConsoleWriter{Out: f, TimeFormat: "15:04:05"})
	defer f.Close()

	// auth and log account metadata when live test tokens are present
	if _, err := os.Stat(".auth_tokens.json"); err == nil {
		auth := Authenticate(AuthConfig{}, ".auth_tokens.json", false)
		user, _ := GetUser(auth)
		drive, _ := GetDrive(auth)
		log.Info().
			Str("account", user.UserPrincipalName).
			Str("type", drive.DriveType).
			Msg("Starting tests")
	}

	os.Exit(m.Run())
}
