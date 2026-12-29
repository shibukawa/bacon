// Package mobile is what ebitenmobile bind makes the Android library of.
package mobile

import (
	"github.com/hajimehoshi/ebiten/v2/mobile"

	"example.com/ebitendemo/game"
)

func init() {
	mobile.SetGame(game.New())
}

// Dummy is exported so that gomobile binds this package.
func Dummy() {}
