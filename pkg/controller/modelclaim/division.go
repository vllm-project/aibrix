/*
Copyright 2026 The Aibrix Team.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package modelclaim

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	modelv1alpha1 "github.com/vllm-project/aibrix/api/model/v1alpha1"
)

// division says why a card is being divided, which decides how small a move is
// still carried out and whether each moved engine's claim is told.
type division struct {
	// minimumChangeBytes is how far some engine's limit has to move for the
	// plan to be carried out at all. Zero carries out every plan.
	minimumChangeBytes int64
	// onlyWhenNeeded carries the plan out only when the card needs dividing,
	// as needsDividing says.
	onlyWhenNeeded bool
	// owedBefore names the engines that were short of KV in the round before,
	// and that its plan would have given more.
	owedBefore []string
	// announce raises a KVLimitSet Event on each claim whose engine was moved.
	announce bool
}

// placementDivision makes room for a model being placed. Every byte of that
// room has to be made, and the neighbours did not ask to give it up, so each
// is told.
var placementDivision = division{announce: true}

// compositionDivision divides a card whose engines changed since it was last
// divided: an instance removed or failed, an engine asleep or awake, or a
// declaration changed. A model being placed divides its card itself. The plan
// the card was last divided by was made for other engines, so every move is
// carried out, and each moved engine's claim is told.
var compositionDivision = division{announce: true}

// stuckDivisionTries is how many divisions of a card may fail in a row before
// the claims on it are warned. A failure now and then is the race with an
// engine that is growing, which the next round plans around.
const stuckDivisionTries = 3

// stuckDivisionWarningEvery is how many failed divisions lie between two
// warnings about the same card. That is five minutes when every round fails. An
// Event expires, and a card that stays stuck should go on saying so.
const stuckDivisionWarningEvery = 30

// loadDivision follows the load on a card. It is planned every round, so it is
// carried out only when the card needs it. A plan in which no limit moves far
// enough to shift memory is left out as a whole. The moves are logged, and not
// raised on the claims.
func loadDivision(hbmUsableBytes int64) division {
	return division{minimumChangeBytes: minimumKVLimitChangeBytes(hbmUsableBytes), onlyWhenNeeded: true}
}

// firstDivision divides a card the controller has not divided or noted since
// it started. Nothing is known of what the card was last divided for, so a
// change of its engines cannot be seen. The card is divided whatever its
// load, and is a load division in everything else.
func firstDivision(hbmUsableBytes int64) division {
	why := loadDivision(hbmUsableBytes)
	why.onlyWhenNeeded = false
	return why
}

// cardDivisionState remembers, for each card, when a division of it was last
// tried, and which engines it was last divided for. It is controller-local:
// after a restart every card is seen for the first time.
type cardDivisionState struct {
	mu        sync.Mutex
	now       func() time.Time
	lastRound map[types.NamespacedName]time.Time
	// dividedFor is what the card was last divided for, and attemptedFor what
	// a division of it was last tried for. They differ while a change of
	// engines waits for a division that works.
	dividedFor   map[types.NamespacedName]string
	attemptedFor map[types.NamespacedName]string
	// failures counts the divisions of a card that have failed in a row, and
	// lastFailure is when the last of them failed.
	failures    map[types.NamespacedName]int
	lastFailure map[types.NamespacedName]time.Time
	// owed names the engines of a card that were short of KV in its last
	// round, and that its plan would have given more. A round that could not
	// account for the card planned nothing, and owes nothing.
	owed map[types.NamespacedName][]string
	// undividedFor is why a card was last left undivided, as one that could
	// not be accounted for.
	undividedFor map[types.NamespacedName]string
	// asked holds the cards that were asked about since the last prune.
	asked      map[types.NamespacedName]bool
	lastPruned time.Time
	// period is how often a card may be divided. Zero keeps
	// DefaultRequeueDuration.
	period time.Duration
}

func newCardDivisionState(now func() time.Time) *cardDivisionState {
	if now == nil {
		now = time.Now
	}
	return &cardDivisionState{
		now:          now,
		lastRound:    make(map[types.NamespacedName]time.Time),
		dividedFor:   make(map[types.NamespacedName]string),
		attemptedFor: make(map[types.NamespacedName]string),
		failures:     make(map[types.NamespacedName]int),
		lastFailure:  make(map[types.NamespacedName]time.Time),
		owed:         make(map[types.NamespacedName][]string),
		undividedFor: make(map[types.NamespacedName]string),
		asked:        make(map[types.NamespacedName]bool),
	}
}

// due reports whether a card is to be divided now, and whether that is because
// its engines changed since it was last divided.
//
// A card whose engines changed is due at once. Any other card is due once a
// round. Every claim on a card reconciles on its own schedule, and each of them
// sees the same card. Without the round, the card would be divided once per
// claim.
//
// A change stays a change until a division for it succeeds. A card may not be
// dividable yet, as while an engine that left is still exiting. It is then
// tried again by the round, and not on every pass. Each try is still made as
// for a change. A card seen for the first time, as every card is after a
// restart, is not taken as changed: its first round divides it, whatever its
// load.
func (s *cardDivisionState) due(card types.NamespacedName, composition string) (divide, changed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.asked[card] = true
	s.pruneLocked(now)
	previous, known := s.dividedFor[card]
	changed = known && previous != composition
	if changed && s.attemptedFor[card] != composition {
		s.attemptedFor[card] = composition
		s.lastRound[card] = now
		return true, true
	}
	if last, found := s.lastRound[card]; found && now.Sub(last) < paceOf(s.period) {
		return false, false
	}
	s.attemptedFor[card] = composition
	s.lastRound[card] = now
	return true, changed
}

// mayBeDue answers as due would, without taking the round or noting the
// attempt. A pass asks it first, from the cache, to learn whether any card is
// due before it lists the claims around the cache.
func (s *cardDivisionState) mayBeDue(card types.NamespacedName, composition string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous, known := s.dividedFor[card]
	if known && previous != composition && s.attemptedFor[card] != composition {
		return true
	}
	last, found := s.lastRound[card]
	return !found || s.now().Sub(last) >= paceOf(s.period)
}

// noted reports whether the controller has divided the card since it started,
// or left it alone as one that needed no division.
func (s *cardDivisionState) noted(card types.NamespacedName) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, known := s.dividedFor[card]
	return known
}

// leftAlone notes the engines a card was left alone for, as one that needed no
// division. A change of its engines can be seen from then on. It also notes
// the engines that are owed more, for the next round to ask about. The count
// of failed divisions stays as it is, since nothing was tried.
func (s *cardDivisionState) leftAlone(card types.NamespacedName, composition string, owed []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dividedFor[card] = composition
	s.owed[card] = owed
}

// owedBefore names the engines of a card that were short of KV in its last
// round, and that its plan would have given more.
func (s *cardDivisionState) owedBefore(card types.NamespacedName) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.owed[card]
}

// noteOwed notes the engines that a round owed more, when its division failed.
// The next round tries again while it owes them more as well.
func (s *cardDivisionState) noteOwed(card types.NamespacedName, owed []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.owed[card] = owed
}

// divided records that a card was divided for these engines: by the round, by
// a division after its engines changed, or by placement. The next pass then
// does not take them for a change, and the card's round starts again.
func (s *cardDivisionState) divided(card types.NamespacedName, composition string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dividedFor[card] = composition
	s.attemptedFor[card] = composition
	s.lastRound[card] = s.now()
	delete(s.failures, card)
	delete(s.lastFailure, card)
	delete(s.owed, card)
}

// leftUndivided notes why a card could not be accounted for, and reports
// whether that is news. A card is looked at every round, and what keeps it
// undivided is worth a line in the log once, not every ten seconds. Such a
// round plans nothing, so it owes no engine anything.
func (s *cardDivisionState) leftUndivided(card types.NamespacedName, why string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.owed, card)
	if s.undividedFor[card] == why {
		return false
	}
	s.undividedFor[card] = why
	return true
}

// accountedFor notes that a card could be accounted for, so that what keeps it
// undivided the next time is news again.
func (s *cardDivisionState) accountedFor(card types.NamespacedName) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.undividedFor, card)
}

// failedAgain counts one more division of a card that did not work, and
// returns how many have failed in a row.
//
// A run of failures ends with a division that works. It also ends when no
// division of the card has failed for more than thirty rounds, which is five
// minutes. Most rounds leave a card alone, so a division that works can be
// rare, and failures that lie hours apart are no run.
func (s *cardDivisionState) failedAgain(card types.NamespacedName) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if last, failed := s.lastFailure[card]; failed && now.Sub(last) > stuckDivisionWarningEvery*DefaultRequeueDuration {
		delete(s.failures, card)
	}
	s.lastFailure[card] = now
	s.failures[card]++
	return s.failures[card]
}

// pruneLocked forgets the cards that nothing asked about between two prunes,
// which is what a deleted pod leaves behind. Two prunes lie five minutes apart
// or more. A card that is there is asked about in every round, so it is kept,
// however long its last round was in coming.
func (s *cardDivisionState) pruneLocked(now time.Time) {
	const horizon = 30 * DefaultRequeueDuration
	if now.Sub(s.lastPruned) < horizon {
		return
	}
	s.lastPruned = now
	for card := range s.lastRound {
		if !s.asked[card] {
			delete(s.lastRound, card)
			delete(s.dividedFor, card)
			delete(s.attemptedFor, card)
			delete(s.failures, card)
			delete(s.lastFailure, card)
			delete(s.owed, card)
			delete(s.undividedFor, card)
		}
	}
	s.asked = make(map[types.NamespacedName]bool)
}

// owedBy names the engines that the plan of a card owes more, as a round that
// follows the load counts them.
func owedBy(ledger podLedger) []string {
	limits, err := planKVLimits(ledger.plannableBytes(), ledger.engines)
	if err != nil {
		return nil
	}
	return shortEnginesOwedMore(ledger.engines, limits, minimumKVLimitChangeBytes(ledger.hbmUsableBytes))
}

// cardOf is the key a pod's card is remembered by.
func cardOf(pod *corev1.Pod) types.NamespacedName {
	return types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}
}

// cardComposition describes the instances recorded on one card in the terms
// that a division depends on. These are whose they are, whether each is awake,
// asleep or failed, whether a request asks to wake it, and what its claim
// declared. Two passes that describe a card the same way would divide it for
// the same engines. Extra entries describe instances about to be recorded,
// which is how placement describes the card it divided.
//
// A request to wake an engine changes the card's account when the pool keeps
// no wake reserve: the engine is charged its reserve again. So the card is
// divided again at once, and its neighbours give the room back.
func cardComposition(claims *modelv1alpha1.ModelClaimList, pod *corev1.Pod, extra ...string) string {
	entries := append([]string(nil), extra...)
	if claims != nil {
		for i := range claims.Items {
			claim := &claims.Items[i]
			for _, instance := range claim.Status.Instances {
				if instance.Pod == pod.Name {
					entries = append(entries, compositionEntry(claim, instance.Phase, wakeAsked(pod, claim.Name)))
				}
			}
		}
	}
	sort.Strings(entries)
	return strings.Join(entries, ",")
}

// compositionEntry describes one instance for cardComposition.
func compositionEntry(claim *modelv1alpha1.ModelClaim, phase modelv1alpha1.ModelClaimPhase, wakeAsked bool) string {
	state := "awake"
	switch phase {
	case modelv1alpha1.ModelClaimSleeping:
		state = "asleep"
		if wakeAsked {
			state = "asleep-asked"
		}
	case modelv1alpha1.ModelClaimFailed:
		state = "failed"
	}
	declared := "undeclared"
	if claim.Spec.PerGPU != nil {
		declared = fmt.Sprintf("%d+%d",
			claim.Spec.PerGPU.MaximumFootprint.Value(), claim.Spec.PerGPU.KVFloor.Value())
	}
	return claim.Name + "/" + state + "/" + declared
}

func (r *ModelClaimReconciler) divisions() *cardDivisionState {
	if r.Divisions == nil {
		// Production and the reconciler tests set this. A reconciler that is
		// built by hand gets its state on the first call, and keeps it.
		r.Divisions = newCardDivisionState(time.Now)
		r.Divisions.period = r.RequeueDuration
	}
	return r.Divisions
}

// divideCards divides again the cards in this claim's pool whose engines all
// declare what they cost. A card whose engines changed is divided at once. Any
// other card is planned once a round, and divided when it needs it. So a share
// follows its load, and does not stay what it was when the last model landed. A
// card nobody could account for is left alone, which includes a card running an
// engine whose claim declares nothing.
func (r *ModelClaimReconciler) divideCards(
	ctx context.Context,
	candidates []corev1.Pod,
	readings *runtimeReadings,
) {
	if len(candidates) == 0 || !r.anyCardMayBeDue(ctx, candidates, r.divisions()) {
		return
	}
	r.divideCardsAsListed(ctx, candidates, readings)
}

// divideCardsAsListed divides the cards that are due by a listing from the API
// server, and does not ask the cache first. A pass that has just taken a
// record back calls it. The cache may still show that record, and the card
// would then read as divided for it.
func (r *ModelClaimReconciler) divideCardsAsListed(
	ctx context.Context,
	candidates []corev1.Pod,
	readings *runtimeReadings,
) {
	if len(candidates) == 0 {
		return
	}
	divisions := r.divisions()
	// The same listing says what is on each card and what each card owes. So
	// the engines that a card is divided for are the ones it is remembered by.
	claims, err := r.listClaimsForAccount(ctx, candidates[0].Namespace)
	if err != nil {
		return
	}
	due := make([]corev1.Pod, 0, len(candidates))
	changed := make(map[string]bool, len(candidates))
	firstSeen := make(map[string]bool, len(candidates))
	compositions := make(map[string]string, len(candidates))
	for i := range candidates {
		pod := &candidates[i]
		composition := cardComposition(claims, pod)
		if composition == "" {
			// Nothing is recorded on this card, so there is nothing to divide,
			// and no reason to read its runtime.
			continue
		}
		divide, engineChange := divisions.due(cardOf(pod), composition)
		if divide {
			due = append(due, *pod)
			changed[pod.Name] = engineChange
			firstSeen[pod.Name] = !divisions.noted(cardOf(pod))
			compositions[pod.Name] = composition
		}
	}
	if len(due) == 0 {
		return
	}

	withoutWakeReserve := r.podsWithoutWakeReserve(ctx, due)
	for i := range due {
		pod := &due[i]
		// Each card is read when its turn comes, and read again when the pass
		// has changed a runtime since it read the card. If it were read with
		// the others, before the first of them is divided, its reading would be
		// as old as the divisions before it. Its engines may have grown since.
		card := due[i : i+1]
		reading := make(map[string]*RuntimeSnapshot, 1)
		if snapshot, err := readings.fresh(ctx, pod); err == nil && snapshot != nil {
			reading[pod.Name] = snapshot
		}
		// Room held for a claim that room is being made for is not handed out.
		ledgers := podLedgersFrom(claims, nil, card, reading, withoutWakeReserve)
		r.reservations().takeFrom(ledgers, pod.Namespace, "", r.now())
		ledger := ledgers[pod.Name]
		if len(ledger.engines) == 0 || !podHasGPUs(*pod, ledger.accelerators) {
			continue
		}
		if !ledger.judgeable {
			if divisions.leftUndivided(cardOf(pod), ledger.blocked) {
				klog.InfoS("left a card undivided, since it cannot be accounted for",
					"pod", klog.KObj(pod), "why", ledger.blocked)
			}
			continue
		}
		divisions.accountedFor(cardOf(pod))
		why := loadDivision(ledger.hbmUsableBytes)
		why.owedBefore = divisions.owedBefore(cardOf(pod))
		switch {
		case changed[pod.Name]:
			why = compositionDivision
		case firstSeen[pod.Name]:
			why = firstDivision(ledger.hbmUsableBytes)
		}
		// A request to wake an engine puts its reserve back, and the card is
		// planned with the waking engine at its floor. A card that cannot hold
		// every reserve put back is still divided, with those engines planned
		// at what they hold asleep. The engines awake then keep their shares
		// while the wake waits for room. Placement still sees the reserves,
		// and the wake takes its room back before the engine wakes.
		engines := ledger.engines
		if _, planErr := planKVLimits(ledger.plannableBytes(), engines); planErr != nil {
			if eased, found := withoutAskedReserves(engines); found {
				engines = eased
			}
		}
		_, err := r.arrangeCard(ctx, pod, ledger, engines, why, readings)
		var alone cardLeftAlone
		if errors.As(err, &alone) {
			// Nothing was tried, so a run of failed divisions is not over.
			divisions.leftAlone(cardOf(pod), compositions[pod.Name], alone.owed)
			continue
		}
		if err != nil {
			klog.V(2).InfoS("could not divide a card", "pod", klog.KObj(pod),
				"enginesChanged", changed[pod.Name], "err", err)
			divisions.noteOwed(cardOf(pod), owedBy(ledger))
			if failures := divisions.failedAgain(cardOf(pod)); failures%stuckDivisionWarningEvery == stuckDivisionTries {
				r.warnCardNotDivided(pod, claims, ledger, failures, err)
			}
			continue
		}
		divisions.divided(cardOf(pod), compositions[pod.Name])
	}
}

// anyCardMayBeDue tells from the cache whether any card could be due, which
// costs no read of the API server. A cache a moment behind can only delay a
// change by a pass, or cost one listing that finds nothing to do. When the
// cache cannot be listed, the answer is yes.
func (r *ModelClaimReconciler) anyCardMayBeDue(
	ctx context.Context,
	candidates []corev1.Pod,
	divisions *cardDivisionState,
) bool {
	cached := &modelv1alpha1.ModelClaimList{}
	if err := r.List(ctx, cached, client.InNamespace(candidates[0].Namespace)); err != nil {
		return true
	}
	for i := range candidates {
		composition := cardComposition(cached, &candidates[i])
		if composition != "" && divisions.mayBeDue(cardOf(&candidates[i]), composition) {
			return true
		}
	}
	return false
}

// warnKVCapacityBelowFloor reports a reduced planning floor on its owner.
// Use a separate warning key so successful limit writes do not reset it.
func (r *ModelClaimReconciler) warnKVCapacityBelowFloor(ctx context.Context, pod *corev1.Pod, engines []engineOnPod) {
	for _, engine := range engines {
		if engine.effectiveKVFloorBytes() >= engine.kvFloorBytes {
			continue
		}
		key := client.ObjectKey{Namespace: pod.Namespace, Name: engine.claimName}
		warningKey := "kv-capacity-below-floor/" + key.String() + "/" + pod.Name
		if !r.limitWarnings().due(warningKey, r.now()) {
			continue
		}
		claim := &modelv1alpha1.ModelClaim{}
		if err := r.Get(ctx, key, claim); err != nil {
			r.limitWarnings().forget(warningKey)
			continue
		}
		r.Recorder.Eventf(claim, corev1.EventTypeWarning, "KVCapacityBelowFloor",
			"model %s on pod %s: startup KV capacity %s is below declared floor %s; using the capacity as its planning floor",
			engine.modelName, pod.Name, gibibytes(engine.effectiveKVFloorBytes()), gibibytes(engine.kvFloorBytes))
	}
}

// warnCardNotDivided tells each claim on a card that the card could not be
// divided through several tries in a row. It is said on the third failure of a
// run, and again after every thirty more failures. A division that fails once
// is usually the race with an engine that is growing, and the next round plans
// around it. One that keeps failing points at an engine whose limit does not
// take, which only the log would show otherwise, since a round raises no
// events.
func (r *ModelClaimReconciler) warnCardNotDivided(
	pod *corev1.Pod,
	claims *modelv1alpha1.ModelClaimList,
	ledger podLedger,
	failures int,
	err error,
) {
	onCard := make(map[string]bool, len(ledger.engines))
	for _, engine := range ledger.engines {
		onCard[engine.claimName] = true
	}
	for i := range claims.Items {
		claim := &claims.Items[i]
		if !onCard[claim.Name] {
			continue
		}
		r.Recorder.Eventf(claim, corev1.EventTypeWarning, "KVLimitFailed",
			"model %s on pod %s: its card could not be divided %d times in a row: %v",
			servedModelName(claim), pod.Name, failures, err)
	}
}
