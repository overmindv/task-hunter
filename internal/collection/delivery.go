package collection

import (
	"encoding/json"
	"fmt"
	"time"
)

const (
	deliveryBatchSize = 100
	deliveryAttempts  = 3
	deliveryBodyLimit = 1 << 20
	deliveryEnvelope  = len(`{"items":[]}`)
	statusDuplicate   = "duplicate"
	statusInvalid     = "invalid"
	statusImportError = "error"
)

// deliverySnapshot сохраняет порядок источника и данные только для ещё не доставленных кандидатов.
type deliverySnapshot struct {
	Entries   []deliveryEntry
	Truncated bool
}

type deliveryEntry struct {
	Candidate   *Candidate `json:",omitempty"`
	MessageID   int64      `json:",omitempty"`
	PublishedAt *time.Time `json:",omitempty"`
	Status      string     `json:",omitempty"`
}

func makeDelivery(candidates []Candidate, truncated bool) deliverySnapshot {
	entries := make([]deliveryEntry, 0, len(candidates))
	seen := make(map[string]bool, len(candidates))
	for _, candidate := range candidates {
		if seen[candidate.ExternalID] {
			continue
		}
		seen[candidate.ExternalID] = true
		entries = append(entries, deliveryEntry{
			Candidate:   &candidate,
			MessageID:   candidate.MessageID,
			PublishedAt: candidate.SourcePublishedAt,
		})
	}

	return deliverySnapshot{
		Entries:   entries,
		Truncated: truncated,
	}
}

func candidateBodySize(candidate Candidate) int {
	raw, err := json.Marshal(candidate)
	if err != nil {
		return deliveryBodyLimit + 1
	}

	return len(raw)
}

// batchEnd учитывает общий лимит JSON на стороне Tasks, включая разделители.
func (d deliverySnapshot) batchEnd(start int) int {
	end := min(start+deliveryBatchSize, len(d.Entries))
	bytes := deliveryEnvelope
	for i := start; i < end; i++ {
		entry := &d.Entries[i]
		if entry.Candidate == nil {
			continue
		}
		size := candidateBodySize(*entry.Candidate)
		if size+deliveryEnvelope > deliveryBodyLimit {
			entry.Candidate, entry.Status = nil, statusInvalid

			continue
		}
		if bytes > deliveryEnvelope {
			bytes++
		}
		bytes += size
		if bytes > deliveryBodyLimit {
			return i
		}
	}

	return end
}

func (d deliverySnapshot) pending(start, end int) ([]Candidate, map[string]int) {
	pending := make([]Candidate, 0, end-start)
	indexes := make(map[string]int, end-start)
	for index := start; index < end; index++ {
		if candidate := d.Entries[index].Candidate; candidate != nil {
			pending = append(pending, *candidate)
			indexes[candidate.ExternalID] = index
		}
	}

	return pending, indexes
}

// record проверяет ответ целиком и сохраняет подтверждённые результаты независимо от их порядка.
func (d deliverySnapshot) record(indexes map[string]int, results []ImportResult) error {
	seen := make(map[string]bool, len(results))
	for _, result := range results {
		if _, ok := indexes[result.ExternalID]; !ok || seen[result.ExternalID] {
			return fmt.Errorf("tasks вернул некорректный список кандидатов")
		}
		switch result.Status {
		case statusImported, statusDuplicate, statusInvalid, statusImportError:
		default:
			return fmt.Errorf("tasks вернул неизвестный результат импорта")
		}
		seen[result.ExternalID] = true
	}

	for _, result := range results {
		if result.Status != statusImportError {
			entry := &d.Entries[indexes[result.ExternalID]]
			entry.Status = result.Status
			entry.Candidate = nil
		}
	}

	return nil
}

// checkpoint не перескакивает через сообщение, для которого ещё нет окончательного результата.
func (d deliverySnapshot) checkpoint(sourceID string) Checkpoint {
	checkpoint := Checkpoint{
		SourceID: sourceID,
	}
	for _, entry := range d.Entries {
		if entry.PublishedAt == nil {
			break
		}
		if entry.Status == "" {
			if checkpoint.LastMessageID == 0 {
				checkpoint.LastPublishedAt = *entry.PublishedAt
			}

			break
		}
		checkpoint.LastMessageID = entry.MessageID
		checkpoint.LastPublishedAt = *entry.PublishedAt
	}

	return checkpoint
}
