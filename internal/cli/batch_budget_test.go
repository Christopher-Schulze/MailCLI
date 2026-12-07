package cli

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"mailcli/internal/mail"
)

// referenceBatchReadBudget is the admission before the running sum: it encodes
// the whole message-free result for every admitted item.
type referenceBatchReadBudget struct {
	limit          int64
	exceeded       bool
	itemExtraBytes int64
	encodedBytes   int64
	measured       outputSizeMeasurement
	failure        error
}

func (budget *referenceBatchReadBudget) admitResult(result mail.BatchResult, index int, request mail.BatchRequest) bool {
	if budget.exceeded {
		return false
	}
	extra, _, err := batchReadItemBytes(result.Items[index], index, request, budget.limit)
	if err == nil {
		budget.itemExtraBytes += extra
		var size int64
		size, err = referenceBatchReadSkeletonBytes(result, request, budget.limit)
		if err == nil && size+budget.itemExtraBytes > budget.limit {
			budget.exceeded = true
			budget.encodedBytes = size + budget.itemExtraBytes
			budget.measured = outputSizeLowerBound
			if result.Skipped == 0 {
				budget.measured = outputSizeExact
			}
		}
	}
	budget.failure = err
	return err == nil && !budget.exceeded
}

func referenceBatchReadSkeletonBytes(result mail.BatchResult, request mail.BatchRequest, limit int64) (int64, error) {
	result.Items = append([]mail.BatchItemResult(nil), result.Items...)
	for index := range result.Items {
		result.Items[index].Message, result.Items[index].Error = nil, nil
	}
	data, err := batchResponseData(result, request, limit, true, true, true, true)
	if err != nil {
		return 0, err
	}
	payload, err := marshalEnvelope(batchJSONEnvelope(result, data))
	return int64(len(payload)), err
}

// randomBatchReadRun builds a read batch, its completed items and a
// completion order.
func randomBatchReadRun(random *rand.Rand) (mail.BatchRequest, mail.BatchResult, []mail.BatchItemResult, []int) {
	views := []string{outputViewMetadata, outputViewPlain, outputViewFull}
	count := 1 + random.IntN(mail.MaximumBatchItems)
	request := mail.BatchRequest{Operation: mail.BatchOperationRead, Concurrency: 1 + random.IntN(mail.MaximumBatchConcurrency), Items: make([]mail.BatchItem, count)}
	initial := mail.BatchResult{Operation: mail.BatchOperationRead, Concurrency: request.Concurrency, Total: count, Skipped: count, Items: make([]mail.BatchItemResult, count)}
	final := make([]mail.BatchItemResult, count)
	for index := range count {
		id := fmt.Sprintf("item-%0*d", 1+random.IntN(4), index)
		view := views[random.IntN(len(views))]
		request.Items[index] = mail.BatchItem{ID: id, Ref: "msg_ref", View: &view}
		initial.Items[index] = mail.BatchItemResult{ID: id, State: mail.BatchItemSkipped,
			Error: &mail.BatchItemError{Code: "batch_canceled", Message: "batch was canceled before item started"}}
		message := projectionMessage()
		message.Content = strings.Repeat("body<&\"\n", random.IntN(400))
		message.Summary.Subject = strings.Repeat("sé", random.IntN(60))
		final[index] = mail.BatchItemResult{ID: id, State: mail.BatchItemCompleted, Message: &message}
		if random.IntN(5) == 0 {
			final[index] = mail.BatchItemResult{ID: id, State: mail.BatchItemFailed,
				Error: &mail.BatchItemError{Code: "not_found", Message: strings.Repeat("e", random.IntN(200))}}
		}
	}
	return request, initial, final, random.Perm(count)
}

func recordBatchReadItem(result *mail.BatchResult, index int, item mail.BatchItemResult) {
	result.Items[index] = item
	result.Completed, result.Failed, result.Skipped = 0, 0, 0
	for _, current := range result.Items {
		switch current.State {
		case mail.BatchItemCompleted:
			result.Completed++
		case mail.BatchItemFailed:
			result.Failed++
		default:
			result.Skipped++
		}
	}
}

// For random batches, completion orders and limits, the running sum admits
// exactly the items the full re-encoding admitted and reports the same bytes.
func TestBatchReadAdmissionRunningSumMatchesFullEncoding(t *testing.T) {
	random := rand.New(rand.NewPCG(1048, 2026))
	exceededRounds := 0
	defer func() {
		if !t.Failed() && (exceededRounds < 100 || exceededRounds == 300) {
			t.Fatalf("%d of 300 rounds exceeded their limit; want both outcomes well covered", exceededRounds)
		}
	}()
	for round := range 300 {
		request, initial, final, order := randomBatchReadRun(random)
		complete := initial
		complete.Items = append([]mail.BatchItemResult(nil), initial.Items...)
		for _, index := range order {
			recordBatchReadItem(&complete, index, final[index])
		}
		data, err := batchResponseData(complete, request, maximumJSONOutputBytes, true, true, true, true)
		if err != nil {
			t.Fatal(err)
		}
		payload, err := marshalEnvelope(batchJSONEnvelope(complete, data))
		if err != nil {
			t.Fatal(err)
		}
		limit := int64(len(payload))
		if round%4 != 0 {
			limit = 1 + random.Int64N(int64(len(payload)))
		}
		current := newBatchReadContentBudget(limit)
		reference := &referenceBatchReadBudget{limit: limit}
		result := initial
		result.Items = append([]mail.BatchItemResult(nil), initial.Items...)
		for step, index := range order {
			recordBatchReadItem(&result, index, final[index])
			got := current.admitResult(result, index, request)
			want := reference.admitResult(result, index, request)
			if got != want {
				t.Fatalf("round %d step %d item %d: admitted %t, reference %t", round, step, index, got, want)
			}
			if !got {
				break
			}
		}
		evidence := current.result()
		if evidence.exceeded {
			exceededRounds++
		}
		if evidence.exceeded != reference.exceeded || evidence.failure != nil || reference.failure != nil ||
			current.itemExtraBytes != reference.itemExtraBytes || current.encodedBytes != reference.encodedBytes || evidence.measured != reference.measured {
			t.Fatalf("round %d: evidence %+v (extra %d, encoded %d), reference %+v", round, evidence,
				current.itemExtraBytes, current.encodedBytes, *reference)
		}
		if round%4 == 0 && (evidence.exceeded || current.itemSkeletonTotal+int64(len(order)-1) > limit) {
			t.Fatalf("round %d: the complete encoding fits its own size but admission stopped", round)
		}
	}
}

func BenchmarkBatchReadAdmission(b *testing.B) {
	random := rand.New(rand.NewPCG(1048, 100))
	request, initial, final, _ := randomBatchReadRun(random)
	for len(request.Items) != mail.MaximumBatchItems {
		request, initial, final, _ = randomBatchReadRun(random)
	}
	for index := range final {
		message := projectionMessage()
		final[index] = mail.BatchItemResult{ID: request.Items[index].ID, State: mail.BatchItemCompleted, Message: &message}
	}
	run := func(b *testing.B, admit func(mail.BatchResult, int) bool) {
		result := initial
		result.Items = append([]mail.BatchItemResult(nil), initial.Items...)
		for index := range final {
			recordBatchReadItem(&result, index, final[index])
			if !admit(result, index) {
				b.Fatalf("item %d not admitted", index)
			}
		}
	}
	b.Run("full_encoding", func(b *testing.B) {
		for b.Loop() {
			budget := &referenceBatchReadBudget{limit: maximumJSONOutputBytes}
			run(b, func(result mail.BatchResult, index int) bool { return budget.admitResult(result, index, request) })
		}
	})
	b.Run("running_sum", func(b *testing.B) {
		for b.Loop() {
			budget := newBatchReadContentBudget(maximumJSONOutputBytes)
			run(b, func(result mail.BatchResult, index int) bool { return budget.admitResult(result, index, request) })
		}
	})
}
