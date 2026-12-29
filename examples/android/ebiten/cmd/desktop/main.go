// Command desktop runs the same game in a window, for trying it on the
// host first: go run ./cmd/desktop
package main

import (
	"log"

	"github.com/hajimehoshi/ebiten/v2"

	"example.com/ebitendemo/game"
)

func main() {
	ebiten.SetWindowSize(360, 640)
	ebiten.SetWindowTitle("ebitendemo")
	if err := ebiten.RunGame(game.New()); err != nil {
		log.Fatal(err)
	}
}
