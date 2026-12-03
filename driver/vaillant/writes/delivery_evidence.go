package writes

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"sync/atomic"
	"time"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

var (
	deliveryClockStart = time.Now()
	deliveryClockEpoch = semreg.ClockEpochID("clock:ebusreg:delivery:" + strconv.FormatInt(deliveryClockStart.UnixNano(), 10))
	deliveryAttempts   atomic.Uint64
)

func deliveryEvaluation(at time.Time) semreg.EvaluationContext {
	return semreg.EvaluationContext{
		EvaluatedAt: semreg.TimePoint{ClockID: "clock.utc", UnixNanoseconds: semreg.Int64(strconv.FormatInt(at.UnixNano(), 10)), UncertaintyNS: "0"},
		EvaluateMonotonic: semreg.MonotonicPoint{
			ClockEpochID: deliveryClockEpoch,
			Nanoseconds:  semreg.Uint64(strconv.FormatInt(at.Sub(deliveryClockStart).Nanoseconds(), 10)),
		},
	}
}

// dispatchDelivery records the sanitized eBUS transport outcome. The digest
// covers the attempt identity and delivery state, without native coordinates.
func dispatchDelivery(start time.Time, state operation.DeliveryState) *operation.DispatchEvidence {
	attempt := string(deliveryClockEpoch) + ":" + strconv.FormatUint(deliveryAttempts.Add(1), 10)
	sum := sha256.Sum256([]byte(attempt + ":" + string(state)))
	completed := deliveryEvaluation(time.Now())
	return &operation.DispatchEvidence{
		AttemptID:          semreg.AttemptID(attempt),
		Started:            deliveryEvaluation(start),
		Completed:          &completed,
		Delivery:           state,
		PossibleSideEffect: state != operation.DeliveryNotSent,
		Evidence: []semreg.EvidenceRef{{
			Owner: "helianthus.ebus.native", Kind: "evidence.native.delivery",
			Digest:   semreg.Digest("sha256:" + hex.EncodeToString(sum[:])),
			Contract: semreg.ContractKernelV1, Access: semreg.EvidenceAccessPublic, Redaction: semreg.RedactionNone,
		}},
	}
}

func writeAcknowledgement(proof *operation.DispatchEvidence, state operation.AckState) *operation.Acknowledgement {
	if state == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(string(proof.AttemptID) + ":" + string(state)))
	return &operation.Acknowledgement{
		State: state,
		At:    proof.Completed.EvaluatedAt,
		Evidence: []semreg.EvidenceRef{{
			Owner: "helianthus.ebus.native", Kind: "evidence.native.acknowledgement",
			Digest:   semreg.Digest("sha256:" + hex.EncodeToString(sum[:])),
			Contract: semreg.ContractKernelV1, Access: semreg.EvidenceAccessPublic, Redaction: semreg.RedactionNone,
		}},
	}
}
