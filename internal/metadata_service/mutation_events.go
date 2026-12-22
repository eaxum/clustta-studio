package metadata_service

import "sync"

const (
	MutationSourceSync        = "sync"
	MutationSourcePublish     = "publish"
	MutationSourcePatch       = "patch"
	MutationSourceIntegration = "integration"
)

// CommittedMutation carries post-commit semantic events for downstream consumers.
type CommittedMutation struct {
	StudioID  string
	ProjectID string
	ActorID   string
	ActorName string
	Source    string
	Events    []AssetActivityEvent
}

// MutationConsumer handles committed project mutations outside the write transaction.
type MutationConsumer func(CommittedMutation)

var (
	mutationConsumersMu sync.RWMutex
	mutationConsumers   []registeredMutationConsumer
	nextConsumerID      int
)

type registeredMutationConsumer struct {
	id int
	fn MutationConsumer
}

// RegisterMutationConsumer subscribes a post-commit consumer and returns an unregister function.
func RegisterMutationConsumer(consumer MutationConsumer) func() {
	if consumer == nil {
		return func() {}
	}
	mutationConsumersMu.Lock()
	id := nextConsumerID
	nextConsumerID++
	mutationConsumers = append(mutationConsumers, registeredMutationConsumer{id: id, fn: consumer})
	mutationConsumersMu.Unlock()

	return func() {
		mutationConsumersMu.Lock()
		defer mutationConsumersMu.Unlock()
		for i, entry := range mutationConsumers {
			if entry.id == id {
				mutationConsumers = append(mutationConsumers[:i], mutationConsumers[i+1:]...)
				return
			}
		}
	}
}

// DispatchCommittedMutation fans out committed events to registered consumers in order.
func DispatchCommittedMutation(mutation CommittedMutation) {
	if len(mutation.Events) == 0 {
		return
	}
	mutationConsumersMu.RLock()
	if len(mutationConsumers) == 0 {
		mutationConsumersMu.RUnlock()
		return
	}
	consumers := make([]MutationConsumer, len(mutationConsumers))
	for i, entry := range mutationConsumers {
		consumers[i] = entry.fn
	}
	mutationConsumersMu.RUnlock()

	for _, fn := range consumers {
		fn(mutation)
	}
}
