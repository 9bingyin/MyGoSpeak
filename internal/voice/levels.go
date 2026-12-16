package voice

import (
	"cmp"
	"slices"

	"mygospeak/internal/audioengine"
	"mygospeak/internal/storage"
)

func (p *Pipeline) saveSpeakerLevels() error {
	if p.store == nil {
		return nil
	}
	levels, err := p.engine.SpeakerLevels()
	if err != nil {
		return err
	}
	slices.SortFunc(levels, func(a, b audioengine.SpeakerLevel) int { return cmp.Compare(a.LevelKey, b.LevelKey) })
	if slices.Equal(levels, p.savedLevels) {
		return nil
	}
	stored := make([]storage.SpeakerLevel, len(levels))
	for i, level := range levels {
		stored[i] = storage.SpeakerLevel(level)
	}
	if err := p.store.SaveSpeakerLevels(stored); err != nil {
		return err
	}
	p.savedLevels = levels
	return nil
}
