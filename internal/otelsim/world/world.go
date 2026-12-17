package world

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"clickcannon/internal/otelsim/kv"
	"clickcannon/internal/otelsim/rnd"
)

// World is the simulated system. Build it once; after that it is read-only
// and safe to use from any number of goroutines.
type World struct {
	Cfg     Config
	LoadCfg LoadConfig
	// Origin is when the generated data begins. Everything in the world
	// started before it, so no entity appears part-way through a run.
	Origin time.Time
	// Ref is the reference time: the end of the backfill window, which is
	// when a live run starts. Relative incident times count from it.
	Ref time.Time

	Nodes     []*Node
	Services  []*Service
	Workloads []*Workload
	Pods      []*Pod
	// Entries are the operations user requests start at, with cumulative
	// weights in Operation.Cum.
	Entries []*Operation

	seed      uint64
	root      *Actor
	incidents []*incident
	matched   map[*incident]bool
	instances map[string]*Instance
	externals map[string]*Actor
	entities  map[string][]*Entity
}

// Node is a cluster node, which is also a host.
type Node struct {
	Index        int
	Name         string // host.name and k8s.node.name
	UID          string
	HostID       string
	IP           string
	Zone         string
	InstanceType string
	CPUs         int
	MemBytes     int64
	DiskBytes    int64
	Start        int64 // boot time, Unix seconds
	Actor        *Actor
	Pods         []*Pod
}

// Service is a running service: its definition plus its pods.
type Service struct {
	*ServiceSpec
	Lang     *Lang
	Actor    *Actor
	Workload *Workload
	Pods     []*Pod
	// Visits is how many operations the service runs per user request.
	Visits float64
}

// Workload is a Kubernetes workload: a Deployment for each service, plus the
// collector DaemonSet.
type Workload struct {
	Kind       string // deployment | daemonset
	Name       string
	Namespace  string
	UID        string
	ReplicaSet string
	RSUID      string
	Image      string
	Tag        string
	Service    *Service // nil for workloads that are not simulated services
	Pods       []*Pod
}

// Pod is one replica of a workload.
type Pod struct {
	Name        string
	UID         string
	IP          string
	Node        *Node
	Workload    *Workload
	Service     *Service
	Container   string // container name
	ContainerID string
	InstanceID  string // service.instance.id
	PID         int
	Start       int64 // Unix seconds
	Actor       *Actor
	resource    kv.Set
}

// Instance is one instance of an infrastructure unit (a PostgreSQL server, a
// Kafka cluster): the endpoint services call and the thing receivers scrape.
type Instance struct {
	Unit    string
	Index   int
	Name    string
	Address string
	Port    int
	Node    *Node // where the collector that scrapes it runs
	Start   int64
	Actor   *Actor
	// Endpoint is the address clients reach the unit at when that is not the
	// instance's own: the service name in front of a unit that runs as
	// several instances. Empty for a unit of one.
	Endpoint string
}

// ClientAddress is the address a client of the instance's unit connects to.
func (in *Instance) ClientAddress() string {
	if in.Endpoint != "" {
		return in.Endpoint
	}
	return in.Address
}

// Entity is one thing telemetry is reported about (a pod, a node, a
// process), with the resource attributes that identify it.
type Entity struct {
	Kind  string
	Key   string // unique within the kind
	Attrs kv.Set // canonical resource attributes, sorted by key
	Actor *Actor
	Node  *Node
	Pod   *Pod     // pods, containers, service instances
	Svc   *Service // set when the entity belongs to a service
	Start int64    // when it started, Unix seconds
}

// Entity kinds the world provides.
const (
	KindCluster    = "cluster"
	KindNode       = "node"
	KindHost       = "host"
	KindNamespace  = "namespace"
	KindDeployment = "deployment"
	KindReplicaSet = "replicaset"
	KindDaemonSet  = "daemonset"
	KindPod        = "pod"
	KindContainer  = "container"
	KindService    = "service" // one per service instance (pod)
	KindProcess    = "process"
)

// Build constructs the world. seed makes it reproducible; origin is when the
// generated data begins and ref is the reference time incidents are placed
// against (the end of the backfill window).
func Build(seed string, cfg Config, load LoadConfig, incidents []Incident, topo *Topology, origin, ref time.Time) (*World, error) {
	if origin.After(ref) {
		origin = ref
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := load.Validate(); err != nil {
		return nil, err
	}
	w := &World{
		Cfg:       cfg,
		LoadCfg:   load,
		Origin:    origin.UTC(),
		Ref:       ref.UTC(),
		seed:      rnd.Hash("world", seed),
		matched:   map[*incident]bool{},
		instances: map[string]*Instance{},
		externals: map[string]*Actor{},
		entities:  map[string][]*Entity{},
	}
	for _, in := range incidents {
		r, err := resolveIncident(in, w.Ref)
		if err != nil {
			return nil, err
		}
		w.incidents = append(w.incidents, r)
	}
	w.root = w.newActor("*", nil, 0, "*")

	w.buildNodes()
	if err := w.buildServices(topo); err != nil {
		return nil, err
	}
	w.buildCollector()
	if err := w.resolve(); err != nil {
		return nil, err
	}
	w.buildEntities()
	return w, nil
}

// newActor creates an actor and attaches the incidents that target any of
// its names.
func (w *World) newActor(id string, parent *Actor, amp float64, names ...string) *Actor {
	a := &Actor{ID: id, w: w, parent: parent, seed: rnd.Mix(w.seed, rnd.Hash("actor", id)), amp: amp}
	for _, in := range w.incidents {
		for _, n := range names {
			if n != "" && in.target == n {
				a.inc = append(a.inc, in)
				w.matched[in] = true
				break
			}
		}
	}
	return a
}

// UnmatchedIncidents names the incidents whose target matched nothing. Call
// it after planning, once every unit instance exists.
func (w *World) UnmatchedIncidents() []string {
	var out []string
	for _, in := range w.incidents {
		if !w.matched[in] {
			out = append(out, fmt.Sprintf("%s (target %q)", in.name, in.target))
		}
	}
	return out
}

// Seed returns the world's seed, for deriving further deterministic values.
func (w *World) Seed() uint64 { return w.seed }

func (w *World) buildNodes() {
	c := w.Cfg
	zones := []string{"a", "b", "c"}
	for i := 0; i < c.Nodes; i++ {
		h := rnd.Hash("node", c.Cluster, strconv.Itoa(i))
		a, b := 10+int(h%6), 2+int((h>>8)%250)
		ip := fmt.Sprintf("10.0.%d.%d", a, b)
		n := &Node{
			Index:     i,
			IP:        ip,
			UID:       rnd.UUID("node-uid", c.Cluster, strconv.Itoa(i)),
			CPUs:      8,
			MemBytes:  32 << 30,
			DiskBytes: 200 << 30,
			Start:     w.Origin.Unix() - 3*86400 - int64(h%(40*86400)),
		}
		z := zones[i%len(zones)]
		switch c.Cloud.Provider {
		case "gcp":
			n.Name = fmt.Sprintf("gke-%s-default-pool-%s-%s", c.Cluster, rnd.ID(8, "pool", c.Cluster), k8sSuffix(h, 4))
			n.HostID = strconv.FormatUint(1e18+h%8e18, 10)
			n.Zone = c.Cloud.Region + "-" + z
			n.InstanceType = "n2-standard-8"
		case "azure":
			n.Name = fmt.Sprintf("aks-nodepool1-%08d-vmss%06d", rnd.Hash("pool", c.Cluster)%100000000, i)
			n.HostID = rnd.UUID("vm", c.Cluster, strconv.Itoa(i))
			n.Zone = c.Cloud.Region + "-" + strconv.Itoa(i%3+1)
			n.InstanceType = "Standard_D8s_v5"
		default:
			n.Name = fmt.Sprintf("ip-%s.%s.compute.internal", strings.ReplaceAll(ip, ".", "-"), c.Cloud.Region)
			n.HostID = "i-0" + rnd.ID(16, "ec2", c.Cluster, strconv.Itoa(i))
			n.Zone = c.Cloud.Region + z
			n.InstanceType = "m6i.2xlarge"
		}
		n.Actor = w.newActor("node/"+n.Name, w.root, 0.06, n.Name, "node/"+strconv.Itoa(i))
		w.Nodes = append(w.Nodes, n)
	}
}

const k8sAlphabet = "bcdfghjklmnpqrstvwxz2456789"

// k8sSuffix is a Kubernetes-style random name suffix.
func k8sSuffix(h uint64, n int) string {
	b := make([]byte, n)
	for i := range b {
		h = rnd.Mix(h, uint64(i))
		b[i] = k8sAlphabet[h%uint64(len(k8sAlphabet))]
	}
	return string(b)
}

func (w *World) buildServices(topo *Topology) error {
	for si, spec := range topo.Services {
		s := &Service{ServiceSpec: spec, Lang: langs[spec.Language]}
		if s.Namespace == "" {
			s.Namespace = "default"
		}
		if s.Version == "" {
			h := rnd.Hash("version", s.Name)
			s.Version = fmt.Sprintf("%d.%d.%d", 1+h%4, (h>>8)%30, (h>>16)%10)
		}
		replicas := s.Replicas
		if replicas == 0 {
			replicas = 2
		}
		s.Actor = w.newActor("service/"+s.Name, w.root, 0.08, s.Name)
		wl := &Workload{
			Kind:      "deployment",
			Name:      s.Name,
			Namespace: s.Namespace,
			UID:       rnd.UUID("deploy", w.Cfg.Cluster, s.Namespace, s.Name),
			Image:     "registry.example.com/" + s.Namespace + "/" + s.Name,
			Tag:       s.Version,
			Service:   s,
		}
		wl.ReplicaSet = s.Name + "-" + k8sSuffix(rnd.Hash("rs", s.Name, s.Version), 9)
		wl.RSUID = rnd.UUID("rs", w.Cfg.Cluster, wl.ReplicaSet)
		s.Workload = wl
		for r := 0; r < replicas; r++ {
			node := w.Nodes[(si*3+r)%len(w.Nodes)]
			p := w.newPod(wl, node, r, wl.ReplicaSet+"-"+k8sSuffix(rnd.Hash("pod", wl.ReplicaSet, strconv.Itoa(r)), 5))
			p.Service = s
			p.Actor = w.newActor("pod/"+p.Name, s.Actor, 0.10, p.Name)
			s.Pods = append(s.Pods, p)
		}
		for _, op := range s.Operations {
			op.Service = s
		}
		w.Services = append(w.Services, s)
		w.Workloads = append(w.Workloads, wl)
	}
	return nil
}

func (w *World) newPod(wl *Workload, node *Node, index int, name string) *Pod {
	h := rnd.Hash("pod", w.Cfg.Cluster, wl.Namespace, name)
	p := &Pod{
		Name:        name,
		UID:         rnd.UUID("pod-uid", w.Cfg.Cluster, name),
		IP:          fmt.Sprintf("10.244.%d.%d", node.Index%250, 2+len(node.Pods)%250),
		Node:        node,
		Workload:    wl,
		Container:   wl.Name,
		ContainerID: rnd.ID(64, "container", w.Cfg.Cluster, name),
		InstanceID:  rnd.UUID("instance", w.Cfg.Cluster, name),
		PID:         1,
		Start:       w.Origin.Unix() - 3600 - int64(h%(9*86400)),
	}
	if p.Start < node.Start+300 {
		p.Start = node.Start + 300
	}
	wl.Pods = append(wl.Pods, p)
	node.Pods = append(node.Pods, p)
	w.Pods = append(w.Pods, p)
	return p
}

// buildCollector adds the OpenTelemetry Collector DaemonSet: one pod on every
// node, as in a typical deployment.
func (w *World) buildCollector() {
	wl := &Workload{
		Kind:      "daemonset",
		Name:      "otel-collector",
		Namespace: "observability",
		UID:       rnd.UUID("ds", w.Cfg.Cluster, "otel-collector"),
		Image:     "otel/opentelemetry-collector-contrib",
		Tag:       "0.130.0",
	}
	actor := w.newActor("workload/otel-collector", w.root, 0.04, "otel-collector")
	for _, n := range w.Nodes {
		p := w.newPod(wl, n, n.Index, "otel-collector-"+k8sSuffix(rnd.Hash("ds-pod", n.Name), 5))
		p.Actor = w.newActor("pod/"+p.Name, actor, 0.05, p.Name)
	}
	w.Workloads = append(w.Workloads, wl)
}

// systemUnit maps a database or messaging system, as named by the semantic
// conventions, to the otelsim unit that monitors it.
var systemUnit = map[string]string{
	"postgresql":           "postgresql",
	"mysql":                "mysql",
	"mariadb":              "mysql",
	"redis":                "redis",
	"mongodb":              "mongodb",
	"elasticsearch":        "elasticsearch",
	"microsoft.sql_server": "sqlserver",
	"oracle.db":            "oracledb",
	"memcached":            "memcached",
	"couchdb":              "couchdb",
	"aerospike":            "aerospike",
	"sap.hana":             "saphana",
	"kafka":                "kafka",
	"rabbitmq":             "rabbitmq",
}

// SystemUnit returns the unit that monitors a database or messaging system,
// or the system name itself when there is none.
func SystemUnit(system string) string {
	if u, ok := systemUnit[system]; ok {
		return u
	}
	return system
}

var unitPorts = map[string]int{
	"postgresql": 5432, "mysql": 3306, "redis": 6379, "mongodb": 27017, "mongodbatlas": 27017,
	"elasticsearch": 9200, "sqlserver": 1433, "oracledb": 1521, "memcached": 11211,
	"couchdb": 5984, "aerospike": 3000, "riak": 8098, "saphana": 30015, "kafka": 9092,
	"rabbitmq": 5672, "nginx": 80, "apache": 80, "haproxy": 8404, "iis": 80,
	"spark": 4040, "flink": 8081, "snowflake": 443, "vcenter": 443, "splunkenterprise": 8089,
}

// Instance returns instance i of an infrastructure unit, creating it on first
// use. It must only be called while the world is being built and planned, not
// from generator goroutines.
func (w *World) Instance(unit string, i int) *Instance {
	key := unit + "/" + strconv.Itoa(i)
	if in, ok := w.instances[key]; ok {
		return in
	}
	name := unit + "-" + strconv.Itoa(i)
	h := rnd.Hash("instance", unit, strconv.Itoa(i))
	in := &Instance{
		Unit:    unit,
		Index:   i,
		Name:    name,
		Address: name + "." + w.Cfg.Environment + ".internal",
		Port:    unitPorts[unit],
		Node:    w.Nodes[int((rnd.Hash("place", unit)+uint64(i))%uint64(len(w.Nodes)))],
		Start:   w.Origin.Unix() - 2*86400 - int64(h%(60*86400)),
	}
	in.Actor = w.newActor("unit/"+key, w.root, 0.10, unit, name)
	w.instances[key] = in
	return in
}

// SetInstances tells the world how many instances a unit runs as. The
// topology binds every call to a unit's first instance; when there are
// several, the services reach them through one name (a load balancer, a
// cluster's service address), so that their spans and client metrics do not
// claim that one node of the cluster takes all the traffic while the unit's
// own metrics show it shared. It does nothing for a unit the topology does
// not use. Like Instance, it is for planning, not for generator goroutines.
func (w *World) SetInstances(unit string, n int) {
	in, ok := w.instances[unit+"/0"]
	if !ok {
		return
	}
	in.Endpoint = ""
	if n > 1 {
		in.Endpoint = unit + "." + w.Cfg.Environment + ".internal"
	}
}

// CallsPerSecond is how many calls a second the simulated services make to
// an instance's unit at mean load: every database statement, cache command
// and published message sent to that kind of system. The instances of a unit
// are one cluster, so the caller shares this between them. It is zero when
// nothing in the topology uses the unit.
func (w *World) CallsPerSecond(in *Instance) float64 {
	per := 0.0
	var walk func(steps []*Step)
	walk = func(steps []*Step) {
		for _, st := range steps {
			if st.Inst != nil && st.Inst.Unit == in.Unit {
				per += st.Visits
			}
			walk(st.Steps)
		}
	}
	for _, s := range w.Services {
		for _, op := range s.Operations {
			walk(op.Steps)
		}
	}
	return per * w.LoadCfg.RPS
}

// Instances lists the instances created so far, sorted by unit and index.
func (w *World) Instances() []*Instance {
	out := make([]*Instance, 0, len(w.instances))
	for _, in := range w.instances {
		out = append(out, in)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Unit != out[j].Unit {
			return out[i].Unit < out[j].Unit
		}
		return out[i].Index < out[j].Index
	})
	return out
}

// external returns the actor for a dependency outside the simulated system.
func (w *World) external(name string) *Actor {
	if a, ok := w.externals[name]; ok {
		return a
	}
	a := w.newActor("external/"+name, w.root, 0.05, name)
	w.externals[name] = a
	return a
}

// resolve links calls to the operations they target, binds database and
// messaging steps to their endpoints, and works out how often everything runs.
func (w *World) resolve() error {
	ops := map[string]*Operation{}
	consumers := map[string][]*Operation{}
	for _, s := range w.Services {
		for _, op := range s.Operations {
			ops[s.Name+"/"+op.Name] = op
			if op.Consume != nil {
				k := op.Consume.System + "/" + op.Consume.Destination
				consumers[k] = append(consumers[k], op)
			}
		}
	}
	var link func(owner *Service, where string, steps []*Step) error
	link = func(owner *Service, where string, steps []*Step) error {
		for _, st := range steps {
			st.Owner = owner
			switch st.Kind {
			case StepCall:
				t, ok := ops[st.Call]
				if !ok {
					return fmt.Errorf("topology: %s calls %q, which is not defined (use \"service/operation name\")", where, st.Call)
				}
				if t.Kind == OpConsumer {
					return fmt.Errorf("topology: %s calls %q, which is a consumer; publish to its destination instead", where, st.Call)
				}
				st.Target = t
			case StepDB:
				st.Inst = w.Instance(SystemUnit(st.DB.System), 0)
				st.Dep = st.Inst.Actor
			case StepPublish:
				st.Inst = w.Instance(SystemUnit(st.Publish.System), 0)
				st.Dep = st.Inst.Actor
				st.Consumers = consumers[st.Publish.System+"/"+st.Publish.Destination]
			case StepHTTP:
				st.Dep = w.external(hostOf(st.HTTP.URL))
			case StepGenAI:
				if st.GenAI.Provider != "" {
					st.Dep = w.external(st.GenAI.Provider)
				}
			}
			if err := link(owner, where, st.Steps); err != nil {
				return err
			}
		}
		return nil
	}
	total := 0.0
	for _, s := range w.Services {
		for _, op := range s.Operations {
			if err := link(s, s.Name+"/"+op.Name, op.Steps); err != nil {
				return err
			}
			if op.Weight > 0 {
				total += op.Weight
			}
		}
	}

	// Expected executions per user request, following every path from the
	// entry operations. The call graph must be acyclic.
	onPath := map[*Operation]bool{}
	var visit func(op *Operation, v float64) error
	var walk func(steps []*Step, v float64) error
	walk = func(steps []*Step, v float64) error {
		for _, st := range steps {
			sv := v * st.Prob() * float64(st.Times())
			st.Visits += sv
			if st.Kind == StepCall {
				if err := visit(st.Target, sv); err != nil {
					return err
				}
			}
			for _, c := range st.Consumers {
				if err := visit(c, sv); err != nil {
					return err
				}
			}
			if err := walk(st.Steps, sv); err != nil {
				return err
			}
		}
		return nil
	}
	visit = func(op *Operation, v float64) error {
		if onPath[op] {
			return fmt.Errorf("topology: operation %s/%s calls itself, directly or through others", op.Service.Name, op.Name)
		}
		onPath[op] = true
		defer delete(onPath, op)
		op.Visits += v
		op.Service.Visits += v
		return walk(op.Steps, v)
	}
	cum := 0.0
	for _, s := range w.Services {
		for _, op := range s.Operations {
			if op.Weight <= 0 {
				continue
			}
			if err := visit(op, op.Weight/total); err != nil {
				return err
			}
			cum += op.Weight
			op.Cum = cum
			w.Entries = append(w.Entries, op)
		}
	}
	return nil
}

func hostOf(url string) string {
	s := url
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.IndexAny(s, "/?"); i >= 0 {
		s = s[:i]
	}
	if i := strings.LastIndex(s, ":"); i >= 0 {
		s = s[:i]
	}
	return s
}

// HostOf returns the host of an absolute URL.
func HostOf(url string) string { return hostOf(url) }

// GenAIAddress returns the API host of a generative-AI provider.
func (w *World) GenAIAddress(provider string) string {
	switch provider {
	case "openai":
		return "api.openai.com"
	case "anthropic":
		return "api.anthropic.com"
	case "aws.bedrock":
		return "bedrock-runtime." + w.Cfg.Cloud.Region + ".amazonaws.com"
	case "azure.ai.openai":
		return "shop-prod.openai.azure.com"
	case "gcp.vertex_ai", "gcp.gemini", "gcp.gen_ai":
		return w.Cfg.Cloud.Region + "-aiplatform.googleapis.com"
	case "cohere":
		return "api.cohere.com"
	case "mistral_ai":
		return "api.mistral.ai"
	case "groq":
		return "api.groq.com"
	case "deepseek":
		return "api.deepseek.com"
	}
	return "api." + strings.ReplaceAll(provider, "_", "-") + ".example"
}

// cloudAttrs are the cloud resource attributes of a node.
func (w *World) cloudAttrs(n *Node) kv.Set {
	platform := map[string]string{"aws": "aws_eks", "gcp": "gcp_kubernetes_engine", "azure": "azure_aks"}[w.Cfg.Cloud.Provider]
	return kv.Set{
		{Key: "cloud.provider", Value: w.Cfg.Cloud.Provider},
		{Key: "cloud.platform", Value: platform},
		{Key: "cloud.region", Value: w.Cfg.Cloud.Region},
		{Key: "cloud.availability_zone", Value: n.Zone},
		{Key: "cloud.account.id", Value: strconv.FormatUint(100000000000+rnd.Hash("account", w.Cfg.Cluster)%899999999999, 10)},
	}
}

// HostAttrs are the resource attributes that identify a node as a host.
func (w *World) HostAttrs(n *Node) kv.Set {
	return kv.Merge(kv.Set{
		{Key: "host.name", Value: n.Name},
		{Key: "host.id", Value: n.HostID},
		{Key: "host.arch", Value: "amd64"},
		{Key: "host.type", Value: n.InstanceType},
		{Key: "os.type", Value: "linux"},
	}, w.cloudAttrs(n))
}

func (w *World) podAttrs(p *Pod) kv.Set {
	out := kv.Set{
		{Key: "k8s.cluster.name", Value: w.Cfg.Cluster},
		{Key: "k8s.namespace.name", Value: p.Workload.Namespace},
		{Key: "k8s.node.name", Value: p.Node.Name},
		{Key: "k8s.pod.name", Value: p.Name},
		{Key: "k8s.pod.uid", Value: p.UID},
		{Key: "k8s.pod.ip", Value: p.IP},
	}
	if p.Workload.Kind == "deployment" {
		out = append(out,
			kv.KV{Key: "k8s.deployment.name", Value: p.Workload.Name},
			kv.KV{Key: "k8s.replicaset.name", Value: p.Workload.ReplicaSet})
	} else {
		out = append(out, kv.KV{Key: "k8s.daemonset.name", Value: p.Workload.Name})
	}
	return out
}

func (w *World) containerAttrs(p *Pod) kv.Set {
	return kv.Set{
		{Key: "k8s.container.name", Value: p.Container},
		{Key: "container.id", Value: p.ContainerID},
		{Key: "container.name", Value: p.Container},
		{Key: "container.image.name", Value: p.Workload.Image},
		{Key: "container.image.tag", Value: p.Workload.Tag},
		{Key: "container.runtime", Value: "containerd"},
	}
}

// Resource returns the resource a service instance reports all its telemetry
// under: what the SDK, the Kubernetes downward API and the collector's
// resource detection add up to in a typical deployment.
func (p *Pod) Resource() kv.Set { return p.resource }

func (w *World) serviceResource(p *Pod) kv.Set {
	s := p.Service
	l := s.Lang
	sdk := kv.Set{
		{Key: "service.name", Value: s.Name},
		{Key: "service.namespace", Value: s.Namespace},
		{Key: "service.version", Value: s.Version},
		{Key: "service.instance.id", Value: p.InstanceID},
		{Key: "deployment.environment.name", Value: w.Cfg.Environment},
		{Key: "telemetry.sdk.name", Value: "opentelemetry"},
		{Key: "telemetry.sdk.language", Value: l.SDKLanguage},
		{Key: "telemetry.sdk.version", Value: l.SDKVersion},
		{Key: "process.runtime.name", Value: l.RuntimeName},
		{Key: "process.runtime.version", Value: l.RuntimeVersion},
		{Key: "process.pid", Value: strconv.Itoa(p.PID)},
		{Key: "process.executable.name", Value: l.Executable},
		{Key: "host.name", Value: p.Node.Name},
		{Key: "host.arch", Value: "amd64"},
		{Key: "os.type", Value: "linux"},
		{Key: "k8s.container.name", Value: p.Container},
		{Key: "container.id", Value: p.ContainerID},
		{Key: "container.image.name", Value: p.Workload.Image},
		{Key: "container.image.tag", Value: p.Workload.Tag},
	}
	if l.Distro != "" {
		sdk = append(sdk,
			kv.KV{Key: "telemetry.distro.name", Value: l.Distro},
			kv.KV{Key: "telemetry.distro.version", Value: l.DistroVersion})
	}
	return kv.Merge(sdk, w.podAttrs(p), w.cloudAttrs(p.Node))
}

// nodeProcesses are the long-running processes found on every node.
var nodeProcesses = []struct {
	name, path, args, owner string
}{
	{"systemd", "/usr/lib/systemd/systemd", "--switched-root --system --deserialize 31", "root"},
	{"kubelet", "/usr/bin/kubelet", "--config /etc/kubernetes/kubelet/config.json --container-runtime-endpoint unix:///run/containerd/containerd.sock", "root"},
	{"containerd", "/usr/bin/containerd", "", "root"},
	{"otelcol-contrib", "/otelcol-contrib", "--config /conf/relay.yaml", "10001"},
	{"sshd", "/usr/sbin/sshd", "-D", "root"},
	{"chronyd", "/usr/sbin/chronyd", "-F 2", "chrony"},
}

func (w *World) buildEntities() {
	add := func(e *Entity) {
		e.Attrs.Sort()
		w.entities[e.Kind] = append(w.entities[e.Kind], e)
	}
	cluster := kv.KV{Key: "k8s.cluster.name", Value: w.Cfg.Cluster}

	add(&Entity{Kind: KindCluster, Key: w.Cfg.Cluster, Actor: w.root, Start: w.Origin.Unix() - 200*86400,
		Attrs: kv.Set{cluster, {Key: "k8s.cluster.uid", Value: rnd.UUID("cluster", w.Cfg.Cluster)}}})

	for _, n := range w.Nodes {
		host := w.HostAttrs(n)
		add(&Entity{Kind: KindHost, Key: n.Name, Attrs: host, Actor: n.Actor, Node: n, Start: n.Start})
		add(&Entity{Kind: KindNode, Key: n.Name, Actor: n.Actor, Node: n, Start: n.Start,
			Attrs: kv.Merge(host, kv.Set{cluster,
				{Key: "k8s.node.name", Value: n.Name},
				{Key: "k8s.node.uid", Value: n.UID},
				{Key: "k8s.kubelet.version", Value: "v1.32.5"},
				{Key: "container.runtime", Value: "containerd"},
				{Key: "container.runtime.version", Value: "1.7.27"},
			})})
		for i, p := range nodeProcesses {
			pid := 1
			if i > 0 {
				pid = 600 + int(rnd.Hash("pid", n.Name, p.name)%3000)
			}
			cmdline := p.path
			if p.args != "" {
				cmdline += " " + p.args
			}
			add(&Entity{Kind: KindProcess, Key: n.Name + "/" + p.name, Actor: n.Actor, Node: n, Start: n.Start + int64(i)*4,
				Attrs: kv.Set{
					{Key: "host.name", Value: n.Name},
					{Key: "os.type", Value: "linux"},
					{Key: "process.pid", Value: strconv.Itoa(pid)},
					{Key: "process.parent_pid", Value: map[bool]string{true: "0", false: "1"}[i == 0]},
					{Key: "process.executable.name", Value: p.name},
					{Key: "process.executable.path", Value: p.path},
					{Key: "process.command", Value: p.path},
					{Key: "process.command_line", Value: cmdline},
					{Key: "process.owner", Value: p.owner},
				}})
		}
	}

	seenNS := map[string]bool{}
	for _, wl := range w.Workloads {
		if !seenNS[wl.Namespace] {
			seenNS[wl.Namespace] = true
			add(&Entity{Kind: KindNamespace, Key: wl.Namespace, Actor: w.root, Start: w.Origin.Unix() - 180*86400,
				Attrs: kv.Set{cluster,
					{Key: "k8s.namespace.name", Value: wl.Namespace},
					{Key: "k8s.namespace.uid", Value: rnd.UUID("ns", w.Cfg.Cluster, wl.Namespace)}}})
		}
		actor := w.root
		if wl.Service != nil {
			actor = wl.Service.Actor
		}
		start := w.Origin.Unix() - 120*86400
		if wl.Kind == "deployment" {
			add(&Entity{Kind: KindDeployment, Key: wl.Namespace + "/" + wl.Name, Actor: actor, Svc: wl.Service, Start: start,
				Attrs: kv.Set{cluster,
					{Key: "k8s.namespace.name", Value: wl.Namespace},
					{Key: "k8s.deployment.name", Value: wl.Name},
					{Key: "k8s.deployment.uid", Value: wl.UID}}})
			add(&Entity{Kind: KindReplicaSet, Key: wl.Namespace + "/" + wl.ReplicaSet, Actor: actor, Svc: wl.Service, Start: start,
				Attrs: kv.Set{cluster,
					{Key: "k8s.namespace.name", Value: wl.Namespace},
					{Key: "k8s.deployment.name", Value: wl.Name},
					{Key: "k8s.replicaset.name", Value: wl.ReplicaSet},
					{Key: "k8s.replicaset.uid", Value: wl.RSUID}}})
		} else {
			add(&Entity{Kind: KindDaemonSet, Key: wl.Namespace + "/" + wl.Name, Actor: actor, Start: start,
				Attrs: kv.Set{cluster,
					{Key: "k8s.namespace.name", Value: wl.Namespace},
					{Key: "k8s.daemonset.name", Value: wl.Name},
					{Key: "k8s.daemonset.uid", Value: wl.UID}}})
		}
		for _, p := range wl.Pods {
			pod := w.podAttrs(p)
			add(&Entity{Kind: KindPod, Key: p.UID, Attrs: kv.Merge(pod), Actor: p.Actor, Node: p.Node, Pod: p, Svc: p.Service, Start: p.Start})
			add(&Entity{Kind: KindContainer, Key: p.ContainerID, Attrs: kv.Merge(pod, w.containerAttrs(p)), Actor: p.Actor, Node: p.Node, Pod: p, Svc: p.Service, Start: p.Start + 2})
			if p.Service != nil {
				p.resource = w.serviceResource(p)
				add(&Entity{Kind: KindService, Key: p.InstanceID, Attrs: p.resource, Actor: p.Actor, Node: p.Node, Pod: p, Svc: p.Service, Start: p.Start + 4})
			}
		}
	}
}

// Entities returns the entities of a kind, or nil for a kind the world does
// not provide.
func (w *World) Entities(kind string) []*Entity { return w.entities[kind] }

// EntityKinds lists the kinds the world provides.
func (w *World) EntityKinds() []string {
	out := make([]string, 0, len(w.entities))
	for k := range w.entities {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Root returns the actor everything else follows: its state is the user
// traffic curve plus any incident that targets "*".
func (w *World) Root() *Actor { return w.root }
