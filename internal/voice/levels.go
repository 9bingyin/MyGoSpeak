package voice

import (
	"cmp"
	"log"
	"slices"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/internal/storage"
)

func (p *Pipeline) saveSpeakerLevels() {
	if p.store == nil {
		return
	}
	levels, err := p.engine.SpeakerLevels()
	if err != nil {
		log.Printf("read speaker levels: %v", err)
		return
	}
	slices.SortFunc(levels, func(a, b audioengine.SpeakerLevel) int { return cmp.Compare(a.LevelKey, b.LevelKey) })
	if slices.Equal(levels, p.savedLevels) {
		return
	}
	stored := make([]storage.SpeakerLevel, len(levels))
	for i, level := range levels {
		stored[i] = storage.SpeakerLevel(level)
	}
	if err := p.store.SaveSpeakerLevels(stored); err != nil {
		log.Printf("save speaker levels: %v", err)
		return
	}
	p.savedLevels = levels
}
