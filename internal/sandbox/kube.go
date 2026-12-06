package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/yaml"
)

// The marks the Kubernetes service puts on every pod it creates. It lists,
// watches and deletes only pods that carry ManagedByLabel=ManagedByValue.
const (
	ManagedByLabel = "app.kubernetes.io/managed-by"
	ManagedByValue = "sandbox-manager"
	// PodTokenEnv is the environment variable the pod's entrypoint reads its
	// pod token from.
	PodTicketEnv = "SANDBOX_POD_TOKEN"
	// MaxTasksEnv is the daemon's task slot count, which the service sets to
	// one whatever the template says. The manager hands a task that has not
	// started to its pod again on the pod's next claim; a daemon with a free
	// slot would claim while it prepares the task and run it twice.
	MaxTasksEnv = "MULTICA_DAEMON_MAX_CONCURRENT_TASKS"
	// PodHostname is the hostname of a pod whose template sets none. Without
	// it the hostname would be the pod's name, which agents print into what
	// reaches Multica.
	PodHostname = "sandbox"
	// DaemonContainer is the name of the container the daemon runs in, when
	// the template has more than one.
	DaemonContainer = "daemon"
)

// Defaults of a KubeService.
const (
	DefaultMaxPods      = 10
	DefaultStartTimeout = time.Minute
	// DefaultStartFailures is how many pods in a row may fail to start for
	// a passing reason before the service counts its pods as broken.
	DefaultStartFailures = 3
	// keptFailures is how many recent failures the inventory lists.
	keptFailures = 20
	// createBackoffMin and createBackoffMax bound the wait after a pod that
	// could not be created or did not start, doubling from one to the other.
	createBackoffMin = 10 * time.Second
	createBackoffMax = 5 * time.Minute
	// resyncInterval is how often the service lists its pods again, in case
	// the watch missed an event.
	resyncInterval = 30 * time.Second
	// apiTimeout bounds one Kubernetes API call.
	apiTimeout = 30 * time.Second
)

// KubeConfig configures a KubeService.
type KubeConfig struct {
	// Client reaches the Kubernetes API.
	Client kubernetes.Interface
	// Namespace is where the pods are created.
	Namespace string
	// Template is the pod every pod is created from (see LoadPodTemplate).
	Template *corev1.Pod
	// OwnerDeployment, when set, names a Deployment in the namespace that
	// owns every pod the service creates from then on (an owner reference,
	// not blocking deletion): tools that follow owners, such as Argo CD,
	// show the pods under it, and deleting it has Kubernetes delete the
	// pods. Its UID is read when the service adopts, which needs get on
	// that Deployment; a refusal stops the service from starting.
	OwnerDeployment string
	// MaxPods is the most pods the service has at once, starting, free,
	// held or being deleted. Zero means DefaultMaxPods.
	MaxPods int
	// WarmPods is how many ready pods the service keeps that no one holds.
	// Zero keeps none: a pod is created only when Create finds none.
	WarmPods int
	// StartTimeout is how long a new pod may take until its daemon first
	// calls the manager. Past it the pod is deleted. Zero means
	// DefaultStartTimeout.
	StartTimeout time.Duration
	// StartFailures is how many pods in a row may fail to start for a
	// passing reason (no node, the start timeout) before the service counts
	// its pods as broken; a failure that recurs on every pod (an image that
	// cannot be pulled, refused credentials, a rejected template) counts at
	// once. Zero means DefaultStartFailures.
	StartFailures int
	// LostRetention is how long a lost pod stays listed. Zero means
	// DefaultLostRetention.
	LostRetention time.Duration
	// Notify is told when a held pod is lost. Nil tells no one.
	Notify Notifier
	// Audit takes the deletion records. Nil records nothing.
	Audit AuditWriter
	// Log is the service's logger. Nil means slog.Default().
	Log *slog.Logger
	// Now is the time source. Nil means time.Now.
	Now func() time.Time
	// TickInterval is how often the service checks start timeouts and the
	// warm pods. Zero means one second.
	TickInterval time.Duration
}

func (c *KubeConfig) normalize() error {
	switch {
	case c.Client == nil:
		return errors.New("a Kubernetes client is required")
	case c.Namespace == "":
		return errors.New("a namespace is required")
	case c.Template == nil:
		return errors.New("a pod template is required")
	case c.MaxPods < 0 || c.WarmPods < 0 || c.StartTimeout < 0 || c.LostRetention < 0 || c.StartFailures < 0:
		return errors.New("pod counts and timeouts must not be negative")
	}
	if _, err := daemonContainer(c.Template); err != nil {
		return err
	}
	if c.MaxPods == 0 {
		c.MaxPods = DefaultMaxPods
	}
	if c.WarmPods > c.MaxPods {
		return fmt.Errorf("warm pods (%d) exceed the most pods (%d)", c.WarmPods, c.MaxPods)
	}
	if c.StartTimeout == 0 {
		c.StartTimeout = DefaultStartTimeout
	}
	if c.StartFailures == 0 {
		c.StartFailures = DefaultStartFailures
	}
	if c.LostRetention == 0 {
		c.LostRetention = DefaultLostRetention
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.TickInterval <= 0 {
		c.TickInterval = time.Second
	}
	return nil
}

// LoadPodTemplate reads the operator's pod YAML. It must be one Pod with the
// daemon's container named DaemonContainer, or with a single container.
// Unknown fields are refused, so a typo fails at start.
func LoadPodTemplate(path string) (*corev1.Pod, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read the pod template: %w", err)
	}
	var pd corev1.Pod
	if err := yaml.UnmarshalStrict(raw, &pd); err != nil {
		return nil, fmt.Errorf("parse the pod template %s: %w", path, err)
	}
	if pd.Kind != "" && pd.Kind != "Pod" {
		return nil, fmt.Errorf("the pod template %s is a %s, not a Pod", path, pd.Kind)
	}
	if _, err := daemonContainer(&pd); err != nil {
		return nil, fmt.Errorf("the pod template %s: %w", path, err)
	}
	return &pd, nil
}

// daemonContainer is the index of the container the pod token goes to.
func daemonContainer(pd *corev1.Pod) (int, error) {
	cs := pd.Spec.Containers
	for i, c := range cs {
		if c.Name == DaemonContainer {
			return i, nil
		}
	}
	if len(cs) == 1 {
		return 0, nil
	}
	if len(cs) == 0 {
		return 0, errors.New("the pod has no container")
	}
	return 0, fmt.Errorf("the pod has %d containers and none is named %q", len(cs), DaemonContainer)
}

// KubeService is the sandbox service for pods it creates through the
// Kubernetes API from a pod template. A pod is ready once its daemon first
// calls the manager with the pod's token. Create takes a ready pod no one
// holds, and Delete deletes the pod: nothing is ever reset.
type KubeService struct {
	cfg KubeConfig
	log *slog.Logger

	mu      sync.Mutex
	pods    map[PodID]*kubePod
	tickets map[string]PodID
	seq     uint64
	// wantUntil keeps one more pod coming than the warm count, after Create
	// found none ready.
	wantUntil time.Time
	// backoffUntil and backoff delay the next creation after a failure.
	backoffUntil time.Time
	backoff      time.Duration
	// problem is the last reason pods could not be created or started, shown
	// in the inventory until a pod gets ready.
	problem     string
	prunedTotal int
	// startFailures counts the pods in a row that failed to start; broken,
	// once they reach StartFailures or one failed for good, is the failure
	// that broke the pods. While broken, only one pod starts at a time, to
	// find out when pods start again; the first that gets ready clears it.
	startFailures int
	broken        *Failure
	// failures are the latest failures, oldest first; failureCounts counts
	// every failure since the service started by kind.
	failures      []Failure
	failureCounts map[FailureKind]int
	notes         []func()
	// run is the context of Run, used for the API calls it starts; nil
	// before Run.
	run context.Context
	// adopted is set once Adopt took over the pods a previous run left.
	adopted bool
	// owner is the owner reference every new pod gets, read from
	// OwnerDeployment; nil without one.
	owner *metav1.OwnerReference
}

type kubePod struct {
	id        PodID
	ticket    string
	seq       uint64
	state     PodState
	createdAt time.Time
	// startBy is when the start timeout began: the creation, or the
	// adoption of a pod a previous run left.
	startBy  time.Time
	readyAt  time.Time
	lastSeen time.Time
	lostAt   time.Time
	// waiting is why the pod is not running yet, from its status.
	waiting string
	// lostWhy is why a lost pod was lost.
	lostWhy string
}

// NewKube returns a sandbox service with no pods. Run starts it.
func NewKube(cfg KubeConfig) (*KubeService, error) {
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	return &KubeService{cfg: cfg, log: cfg.Log, pods: map[PodID]*kubePod{}, tickets: map[string]PodID{},
		failureCounts: map[FailureKind]int{}}, nil
}

func (k *KubeService) now() time.Time { return k.cfg.Now() }

// MaxPods is the most pods the service has at once: the budget.
func (k *KubeService) MaxPods() int { return k.cfg.MaxPods }

// StartTimeout is how long a new pod may take to get ready.
func (k *KubeService) StartTimeout() time.Duration { return k.cfg.StartTimeout }

// lock locks the service and returns the call that unlocks it and then runs
// the notes made meanwhile, outside the lock.
func (k *KubeService) lock() (unlock func()) {
	k.mu.Lock()
	return func() {
		notes := k.notes
		k.notes = nil
		k.mu.Unlock()
		for _, n := range notes {
			n()
		}
	}
}

func (k *KubeService) selector() string { return ManagedByLabel + "=" + ManagedByValue }

// Run watches the pods, times out the ones that do not start and keeps the
// warm pods, until ctx ends. Without an Adopt before it, it deletes every pod
// a previous run left, which no caller holds.
func (k *KubeService) Run(ctx context.Context) {
	k.mu.Lock()
	k.run = ctx
	adopted := k.adopted
	k.mu.Unlock()
	if !adopted {
		_ = k.Adopt(ctx, nil)
	}
	go k.watchLoop(ctx)
	t := time.NewTicker(k.cfg.TickInterval)
	defer t.Stop()
	resync := time.NewTicker(resyncInterval)
	defer resync.Stop()
	k.tick()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			k.tick()
		case <-resync.C:
			k.resync(ctx)
		}
	}
}

func (k *KubeService) tick() {
	defer k.lock()()
	k.sweepLocked()
	k.topUpLocked()
}

// sweepLocked deletes pods that did not start in time and prunes lost pods
// past their retention.
func (k *KubeService) sweepLocked() {
	now := k.now()
	for _, pd := range k.pods {
		switch {
		case pd.state == PodStarting && now.Sub(pd.startBy) > k.cfg.StartTimeout:
			f := startTimedOut(pd.id, k.cfg.StartTimeout, pd.waiting)
			f.Pod = pd.id
			k.startFailedLocked(f)
			k.loseLocked(pd, f.String())
			k.deleteLocked(pd.id)
		case pd.state == PodLost && now.Sub(pd.lostAt) > k.cfg.LostRetention:
			delete(k.pods, pd.id)
			delete(k.tickets, pd.ticket)
			k.prunedTotal++
		}
	}
}

// topUpLocked creates pods until the ready and starting ones no one holds
// reach the warm count, plus one while Create recently found none, within
// the most pods and outside a backoff.
func (k *KubeService) topUpLocked() {
	now := k.now()
	if k.run == nil || now.Before(k.backoffUntil) {
		return
	}
	spare, total := 0, 0
	for _, pd := range k.pods {
		if pd.state == PodLost {
			continue
		}
		total++
		if pd.state == PodFree || pd.state == PodStarting {
			spare++
		}
	}
	want := k.cfg.WarmPods
	if now.Before(k.wantUntil) {
		want++
	}
	if k.broken != nil {
		// One pod at a time finds out whether pods start again.
		starting := 0
		for _, pd := range k.pods {
			if pd.state == PodStarting {
				starting++
			}
		}
		want = min(want, spare-starting+1)
	}
	for ; spare < want && total < k.cfg.MaxPods; spare, total = spare+1, total+1 {
		k.createLocked()
	}
}

// createLocked adds a starting pod and creates it in Kubernetes.
func (k *KubeService) createLocked() {
	now := k.now()
	pd := &kubePod{ticket: podTicketPrefix + randomHex(32), state: PodStarting, createdAt: now, startBy: now}
	for {
		pd.id = PodID("sandbox-" + randomHex(5))
		if k.pods[pd.id] == nil {
			break
		}
	}
	k.seq++
	pd.seq = k.seq
	k.pods[pd.id], k.tickets[pd.ticket] = pd, pd.id
	obj := k.podObject(pd)
	ctx := k.run
	go func() {
		c, cancel := context.WithTimeout(ctx, apiTimeout)
		defer cancel()
		_, err := k.cfg.Client.CoreV1().Pods(k.cfg.Namespace).Create(c, obj, metav1.CreateOptions{})
		if err == nil {
			k.log.Info("pod created", "pod", pd.id)
			return
		}
		f := apiFailure(PhaseCreate, "create pod "+string(pd.id), err)
		f.Pod = pd.id
		k.log.Error("kubernetes", "error", f.What)
		defer k.lock()()
		k.startFailedLocked(f)
		if cur := k.pods[pd.id]; cur == pd {
			delete(k.pods, pd.id)
			delete(k.tickets, pd.ticket)
		}
	}()
}

// podObject is the template with the service's own fields set.
func (k *KubeService) podObject(pd *kubePod) *corev1.Pod {
	obj := k.cfg.Template.DeepCopy()
	obj.TypeMeta = metav1.TypeMeta{}
	obj.ObjectMeta = metav1.ObjectMeta{
		Name:        string(pd.id),
		Namespace:   k.cfg.Namespace,
		Labels:      map[string]string{},
		Annotations: map[string]string{},
	}
	for key, v := range k.cfg.Template.Labels {
		obj.Labels[key] = v
	}
	for key, v := range k.cfg.Template.Annotations {
		obj.Annotations[key] = v
	}
	obj.Labels[ManagedByLabel] = ManagedByValue
	if k.owner != nil {
		obj.OwnerReferences = []metav1.OwnerReference{*k.owner}
	}
	obj.Spec.RestartPolicy = corev1.RestartPolicyNever
	if obj.Spec.Hostname == "" {
		obj.Spec.Hostname = PodHostname
	}
	i, _ := daemonContainer(obj)
	c := &obj.Spec.Containers[i]
	env := c.Env[:0:0]
	for _, e := range c.Env {
		if e.Name != PodTicketEnv && e.Name != MaxTasksEnv {
			env = append(env, e)
		}
	}
	c.Env = append(env, corev1.EnvVar{Name: PodTicketEnv, Value: pd.ticket}, corev1.EnvVar{Name: MaxTasksEnv, Value: "1"})
	return obj
}

// resolveOwner reads the UID of OwnerDeployment, once.
func (k *KubeService) resolveOwner(ctx context.Context) error {
	name := k.cfg.OwnerDeployment
	unlock := k.lock()
	done := name == "" || k.owner != nil
	unlock()
	if done {
		return nil
	}
	c, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	d, err := k.cfg.Client.AppsV1().Deployments(k.cfg.Namespace).Get(c, name, metav1.GetOptions{})
	switch {
	case apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err):
		return fmt.Errorf("SANDBOX_POD_OWNER: Kubernetes refused to read deployment %s; the manager needs get on it: %w", name, err)
	case apierrors.IsNotFound(err):
		return fmt.Errorf("SANDBOX_POD_OWNER: no deployment %s in namespace %s", name, k.cfg.Namespace)
	case err != nil:
		return fmt.Errorf("SANDBOX_POD_OWNER: read deployment %s: %w", name, err)
	}
	no := false
	ref := &metav1.OwnerReference{APIVersion: "apps/v1", Kind: "Deployment", Name: d.Name, UID: d.UID,
		Controller: &no, BlockOwnerDeletion: &no}
	defer k.lock()()
	k.owner = ref
	k.log.Info("new pods are owned by a deployment", "deployment", name)
	return nil
}

// failed logs a failed API call and keeps its reason for the inventory, and
// returns it.
func (k *KubeService) failed(what string, err error) string {
	why := what + ": " + err.Error()
	if apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) {
		why = "Kubernetes refused the manager's credentials: " + why
	}
	k.log.Error("kubernetes", "error", why)
	unlock := k.lock()
	k.setProblemLocked(why)
	unlock()
	return why
}

func isNotFound(err error) bool { return apierrors.IsNotFound(err) }

func (k *KubeService) setProblemLocked(why string) { k.problem = why }

func (k *KubeService) backOffLocked() {
	switch {
	case k.backoff == 0:
		k.backoff = createBackoffMin
	case k.backoff < createBackoffMax:
		k.backoff = min(2*k.backoff, createBackoffMax)
	}
	k.backoffUntil = k.now().Add(k.backoff)
}

// failLocked keeps a failure for the inventory.
func (k *KubeService) failLocked(f Failure) {
	if f.At.IsZero() {
		f.At = k.now()
	}
	k.failureCounts[f.Kind]++
	k.failures = append(k.failures, f)
	if len(k.failures) > keptFailures {
		k.failures = append([]Failure(nil), k.failures[len(k.failures)-keptFailures:]...)
	}
}

// startFailedLocked takes a pod that could not be created or did not start:
// it shows why, delays the next creation, and breaks the pods once failures
// recur.
func (k *KubeService) startFailedLocked(f Failure) {
	if f.At.IsZero() {
		f.At = k.now()
	}
	k.failLocked(f)
	k.log.Warn("pod did not start", "pod", f.Pod, "kind", f.Kind, "reason", f.What)
	k.setProblemLocked(f.String())
	k.backOffLocked()
	k.startFailures++
	if !f.Permanent() && k.startFailures < k.cfg.StartFailures {
		return
	}
	if k.broken == nil {
		k.log.Error("pods are broken: one pod at a time will try until one starts", "kind", f.Kind, "reason", f.What,
			"failures_in_a_row", k.startFailures)
	}
	k.broken = &f
}

// loseLocked marks the pod lost and tells the caller when it held it.
func (k *KubeService) loseLocked(pd *kubePod, why string) {
	if pd.state == PodLost {
		return
	}
	held := pd.state == PodHeld
	pd.state, pd.lostAt, pd.lostWhy = PodLost, k.now(), why
	if held && k.cfg.Notify != nil {
		n, id := k.cfg.Notify, pd.id
		k.notes = append(k.notes, func() { n.Lost(id, why) })
	}
}

// deleteLocked deletes the pod in Kubernetes, in the background.
func (k *KubeService) deleteLocked(id PodID) {
	if k.run == nil {
		return
	}
	ctx := k.run
	go k.deleteAPI(ctx, string(id))
}

func (k *KubeService) deleteAPI(ctx context.Context, name string) {
	c, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	err := k.cfg.Client.CoreV1().Pods(k.cfg.Namespace).Delete(c, name, metav1.DeleteOptions{})
	if err != nil && !isNotFound(err) {
		k.failed("delete pod "+name, err)
	}
}

// Authenticate returns the pod that holds the pod token. The first call
// makes a starting pod ready: its daemon is up and reaches the manager.
func (k *KubeService) Authenticate(ticket string) (PodID, bool) {
	defer k.lock()()
	id, ok := k.tickets[ticket]
	if !ok {
		return "", false
	}
	pd := k.pods[id]
	if pd == nil || pd.state == PodLost {
		return "", false
	}
	now := k.now()
	pd.lastSeen = now
	if pd.state == PodStarting {
		pd.state, pd.readyAt = PodFree, now
		k.backoff, k.problem, k.startFailures = 0, "", 0
		if k.broken != nil {
			k.log.Info("pods start again", "pod", pd.id, "broken_by", k.broken.Kind)
			k.broken = nil
		}
		k.log.Info("pod ready", "pod", pd.id, "after", now.Sub(pd.createdAt).Round(time.Second).String())
	}
	return id, true
}

// Create acquires a ready pod no one holds, the one ready longest first. With
// none it returns ErrNoCapacity, with the reason pods are not starting when
// one is known, and has one more pod created.
func (k *KubeService) Create(ctx context.Context) (PodID, error) {
	defer k.lock()()
	k.sweepLocked()
	var pick *kubePod
	for _, pd := range k.pods {
		if pd.state == PodFree && (pick == nil || pd.readyAt.Before(pick.readyAt) || pd.readyAt.Equal(pick.readyAt) && pd.seq < pick.seq) {
			pick = pd
		}
	}
	if pick == nil {
		k.wantUntil = k.now().Add(k.cfg.StartTimeout)
		k.topUpLocked()
		if k.problem != "" {
			return "", fmt.Errorf("%w: %s", ErrNoCapacity, k.problem)
		}
		return "", ErrNoCapacity
	}
	pick.state = PodHeld
	k.topUpLocked()
	return pick.id, nil
}

// Delete deletes a pod. A lost or unknown pod is left alone.
func (k *KubeService) Delete(ctx context.Context, id PodID, label AuditLabel) error {
	defer k.lock()()
	pd := k.pods[id]
	if pd == nil || pd.state == PodLost {
		return nil
	}
	// A pod deleted on purpose leaves the inventory at once; only a lost pod
	// stays listed, with its reason.
	delete(k.pods, id)
	delete(k.tickets, pd.ticket)
	k.log.Info("pod deleted", "pod", id, "reason", label.Reason)
	if k.cfg.Audit != nil {
		k.cfg.Audit.Record(AuditRecord{
			Time: k.now().UTC(), Action: AuditDelete, Decision: AuditAllow, Reason: "pod deleted: " + label.Reason,
			TaskID: label.TaskID, WorkspaceID: label.WorkspaceID, Initiator: label.Initiator,
			PodID: string(id), PodName: string(id),
		})
	}
	k.deleteLocked(id)
	k.topUpLocked()
	return nil
}

// watchLoop follows the pods' status until ctx ends, watching again whenever
// a watch ends.
func (k *KubeService) watchLoop(ctx context.Context) {
	for ctx.Err() == nil {
		w, err := k.cfg.Client.CoreV1().Pods(k.cfg.Namespace).Watch(ctx, metav1.ListOptions{LabelSelector: k.selector()})
		if err != nil {
			k.failed("watch the pods", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			continue
		}
		for ev := range w.ResultChan() {
			pd, ok := ev.Object.(*corev1.Pod)
			if !ok {
				continue
			}
			k.observe(pd, ev.Type == watch.Deleted)
		}
		w.Stop()
	}
}

// resync lists the pods again and treats every pod of ours that Kubernetes
// no longer has as deleted.
func (k *KubeService) resync(ctx context.Context) {
	c, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	list, err := k.cfg.Client.CoreV1().Pods(k.cfg.Namespace).List(c, metav1.ListOptions{LabelSelector: k.selector()})
	if err != nil {
		k.failed("list the pods", err)
		return
	}
	seen := map[PodID]bool{}
	for i := range list.Items {
		seen[PodID(list.Items[i].Name)] = true
		k.observe(&list.Items[i], false)
	}
	defer k.lock()()
	cutoff := k.now().Add(-apiTimeout)
	for _, pd := range k.pods {
		// A pod created moments ago may not be listed yet.
		if pd.state != PodLost && !seen[pd.id] && pd.createdAt.Before(cutoff) {
			f := Failure{Pod: pd.id, Phase: PhaseRun, Kind: FailDeleted, What: "pod " + string(pd.id) + " no longer exists", Advice: adviceRunAgain}
			if pd.state == PodStarting {
				f.Phase = PhaseStart
				k.startFailedLocked(f)
			} else {
				k.failLocked(f)
			}
			k.loseLocked(pd, f.String())
		}
	}
}

// observe takes one pod's status from Kubernetes.
func (k *KubeService) observe(obj *corev1.Pod, deleted bool) {
	defer k.lock()()
	pd := k.pods[PodID(obj.Name)]
	if pd == nil || pd.state == PodLost {
		return
	}
	f, gone := podGone(obj, deleted)
	if !gone && pd.state == PodStarting {
		f, gone = startBlocked(obj)
	}
	if gone {
		f.Pod = pd.id
		if pd.state == PodStarting {
			f.Phase = PhaseStart
			k.startFailedLocked(f)
		} else {
			f.Phase = PhaseRun
			k.log.Warn("pod ended", "pod", pd.id, "state", pd.state, "kind", f.Kind, "reason", f.What)
			k.failLocked(f)
		}
		k.loseLocked(pd, f.String())
		k.deleteLocked(pd.id)
		return
	}
	pd.waiting = podWaiting(obj)
}

// hasLivenessProbe reports whether the container has a liveness probe.
func hasLivenessProbe(pd *corev1.Pod, container string) bool {
	for _, c := range pd.Spec.Containers {
		if c.Name == container {
			return c.LivenessProbe != nil
		}
	}
	return false
}

// memoryLimit names the container's memory limit, for an out-of-memory
// reason.
func memoryLimit(pd *corev1.Pod, container string) string {
	for _, c := range pd.Spec.Containers {
		if c.Name != container {
			continue
		}
		if q, ok := c.Resources.Limits[corev1.ResourceMemory]; ok {
			return " (limit " + q.String() + ")"
		}
	}
	return ""
}

// podWaiting is why a pod that has not started is still waiting, when its
// status says.
func podWaiting(pd *corev1.Pod) string {
	for _, c := range pd.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Message != "" {
			return notScheduled + c.Message
		}
	}
	for _, cs := range pd.Status.ContainerStatuses {
		if w := cs.State.Waiting; w != nil && w.Reason != "" && w.Reason != "ContainerCreating" {
			msg := w.Reason
			if w.Message != "" {
				msg += ": " + w.Message
			}
			return strings.TrimSpace(msg)
		}
	}
	return ""
}

// Pod reports one pod; false when the service does not know it.
func (k *KubeService) Pod(id PodID) (PodInfo, bool) {
	defer k.lock()()
	pd := k.pods[id]
	if pd == nil {
		return PodInfo{}, false
	}
	return pd.info(), true
}

// Inventory lists the pods in creation order, with the last reason pods
// could not be created or started.
func (k *KubeService) Inventory() Inventory {
	defer k.lock()()
	list := make([]*kubePod, 0, len(k.pods))
	for _, pd := range k.pods {
		list = append(list, pd)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].seq < list[j].seq })
	inv := Inventory{Pods: make([]PodInfo, 0, len(list)), PrunedTotal: k.prunedTotal, Problem: k.problem,
		FailureCounts: make(map[FailureKind]int, len(k.failureCounts))}
	if k.broken != nil {
		inv.Broken = k.broken.String()
	}
	for i := len(k.failures) - 1; i >= 0; i-- {
		inv.Failures = append(inv.Failures, k.failures[i])
	}
	for kind, n := range k.failureCounts {
		inv.FailureCounts[kind] = n
	}
	for _, pd := range list {
		inv.Pods = append(inv.Pods, pd.info())
	}
	return inv
}

func (pd *kubePod) info() PodInfo {
	reason := pd.lostWhy
	if pd.state == PodStarting {
		reason = pd.waiting
	}
	return PodInfo{ID: pd.id, Label: string(pd.id), State: pd.state, CreatedAt: pd.createdAt, LastSeen: pd.lastSeen, Reason: reason}
}

// MarkTask does nothing: no one asks this service where a caller runs.
func (k *KubeService) MarkTask(context.Context, PodID, string) error { return nil }

// Want does nothing: the warm count is fixed, since pods start cold.
func (k *KubeService) Want(int) {}

// Pause is not supported: a pod's files go with it.
func (k *KubeService) Pause(context.Context, PodID) error { return ErrUnsupported }

// Resume is not supported.
func (k *KubeService) Resume(context.Context, PodID) error { return ErrUnsupported }

// PutFiles is not supported.
func (k *KubeService) PutFiles(context.Context, PodID, string, io.Reader) error {
	return ErrUnsupported
}

// GetFiles is not supported.
func (k *KubeService) GetFiles(context.Context, PodID, string) (io.ReadCloser, error) {
	return nil, ErrUnsupported
}

// Exec is not supported.
func (k *KubeService) Exec(context.Context, PodID, Command) (Result, error) {
	return Result{}, ErrUnsupported
}

var _ Service = (*KubeService)(nil)
