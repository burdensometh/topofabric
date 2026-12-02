package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"topofabric/internal/model"
)

type Spec struct {
	CDIVersion  string            `json:"cdiVersion"`
	Kind        string            `json:"kind"`
	Devices     []Device          `json:"devices"`
	Annotations map[string]string `json:"annotations,omitempty"`
}
type Device struct {
	Name           string            `json:"name"`
	ContainerEdits ContainerEdits    `json:"containerEdits"`
	Annotations    map[string]string `json:"annotations,omitempty"`
}
type ContainerEdits struct {
	DeviceNodes []Node   `json:"deviceNodes,omitempty"`
	Env         []string `json:"env,omitempty"`
	Hooks       []Hook   `json:"hooks,omitempty"`
}
type Node struct {
	HostPath    string `json:"hostPath"`
	Path        string `json:"path"`
	Type        string `json:"type,omitempty"`
	Permissions string `json:"permissions,omitempty"`
}
type Hook struct {
	HookName string   `json:"hookName"`
	Path     string   `json:"path"`
	Args     []string `json:"args,omitempty"`
}

func Render(inv model.Inventory, alloc model.Allocation) (Spec, error) {
	if err := inv.Validate(); err != nil {
		return Spec{}, err
	}
	if len(alloc.FunctionIDs) == 0 {
		return Spec{}, errors.New("empty allocation")
	}
	if alloc.ObservationGeneration != inv.Generation {
		return Spec{}, fmt.Errorf("allocation generation %d differs from inventory %d", alloc.ObservationGeneration, inv.Generation)
	}
	ids := append([]string(nil), alloc.FunctionIDs...)
	sort.Strings(ids)
	devices := make([]Device, 0, len(ids))
	seenPaths := map[string]string{}
	for _, id := range ids {
		f, ok := inv.Functions[id]
		if !ok {
			return Spec{}, fmt.Errorf("allocation references missing function %s", id)
		}
		nodes := make([]Node, 0, len(f.Nodes))
		for _, n := range f.Nodes {
			target := n.ContainerPath
			if target == "" {
				target = n.Path
			}
			if prior := seenPaths[target]; prior != "" && prior != n.Path {
				return Spec{}, fmt.Errorf("container path %s maps both %s and %s", target, prior, n.Path)
			}
			seenPaths[target] = n.Path
			nodes = append(nodes, Node{HostPath: n.Path, Path: target, Type: n.Type, Permissions: n.Permissions})
		}
		sort.Slice(nodes, func(i, j int) bool { return nodes[i].Path < nodes[j].Path })
		devices = append(devices, Device{Name: safeName(id), ContainerEdits: ContainerEdits{DeviceNodes: nodes, Env: []string{"TOPOFABRIC_FUNCTION=" + id, "TOPOFABRIC_GENERATION=" + fmt.Sprint(inv.Generation)}}, Annotations: map[string]string{"topofabric.io/pci": f.PCIAddress, "topofabric.io/pf": f.PF, "topofabric.io/iommu": fmt.Sprint(f.IOMMUGroup), "topofabric.io/numa": fmt.Sprint(f.NUMANode)}})
	}
	return Spec{CDIVersion: "0.6.0", Kind: "topofabric.io/device", Devices: devices, Annotations: map[string]string{"topofabric.io/allocation": alloc.ID, "topofabric.io/request": alloc.RequestID, "topofabric.io/observation-generation": fmt.Sprint(inv.Generation), "topofabric.io/manifest-generation": fmt.Sprint(alloc.ManifestGeneration)}}, nil
}

func safeName(s string) string {
	b := strings.Builder{}
	for _, r := range strings.ToLower(s) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}
func Encode(w io.Writer, spec Spec) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(spec)
}
func Decode(r io.Reader) (Spec, error) {
	dec := json.NewDecoder(io.LimitReader(r, 8<<20))
	dec.DisallowUnknownFields()
	var s Spec
	if err := dec.Decode(&s); err != nil {
		return Spec{}, err
	}
	if s.CDIVersion == "" || s.Kind != "topofabric.io/device" {
		return Spec{}, errors.New("unsupported CDI spec")
	}
	names := map[string]bool{}
	for _, d := range s.Devices {
		if d.Name == "" || names[d.Name] {
			return Spec{}, fmt.Errorf("invalid duplicate or empty device %q", d.Name)
		}
		names[d.Name] = true
	}
	return s, nil
}

type Publisher struct {
	Dir          string
	BeforeRename func(temp, final string) error
}
type Publication struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

// PathFor returns the deterministic final manifest path for an allocation ID.
// Retries and crash repair reuse this path, so one allocation never produces
// a second manifest document.
func (p Publisher) PathFor(allocationID string) string {
	return filepath.Join(p.Dir, safeName(allocationID)+".json")
}

func (p Publisher) Publish(name string, spec Spec) (Publication, error) {
	if p.Dir == "" {
		return Publication{}, errors.New("publication directory required")
	}
	if err := os.MkdirAll(p.Dir, 0o750); err != nil {
		return Publication{}, err
	}
	final := p.PathFor(name)
	tmp, err := os.CreateTemp(p.Dir, ".topofabric-*.tmp")
	if err != nil {
		return Publication{}, err
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		tmp.Close()
		if !ok {
			os.Remove(tmpName)
		}
	}()
	h := sha256.New()
	mw := io.MultiWriter(tmp, h)
	if err := Encode(mw, spec); err != nil {
		return Publication{}, err
	}
	if err := tmp.Sync(); err != nil {
		return Publication{}, err
	}
	info, err := tmp.Stat()
	if err != nil {
		return Publication{}, err
	}
	if err := tmp.Chmod(0o640); err != nil {
		return Publication{}, err
	}
	if err := tmp.Close(); err != nil {
		return Publication{}, err
	}
	if p.BeforeRename != nil {
		if err := p.BeforeRename(tmpName, final); err != nil {
			return Publication{}, err
		}
	}
	if err := os.Rename(tmpName, final); err != nil {
		return Publication{}, err
	}
	if err := syncDir(p.Dir); err != nil {
		return Publication{}, err
	}
	ok = true
	return Publication{Path: final, SHA256: hex.EncodeToString(h.Sum(nil)), Bytes: info.Size()}, nil
}
func syncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func Read(path string) (Spec, Publication, error) {
	f, err := os.Open(path)
	if err != nil {
		return Spec{}, Publication{}, err
	}
	defer f.Close()
	h := sha256.New()
	tee := io.TeeReader(f, h)
	spec, err := Decode(tee)
	if err != nil {
		return Spec{}, Publication{}, err
	}
	info, err := f.Stat()
	if err != nil {
		return Spec{}, Publication{}, err
	}
	return spec, Publication{Path: path, SHA256: hex.EncodeToString(h.Sum(nil)), Bytes: info.Size()}, nil
}
