package discovery

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"topofabric/internal/model"
)

type Scanner struct {
	Root  string
	Clock func() time.Time
}

type rawNode struct {
	Path, ContainerPath, Type string
	Major, Minor              int
	Permissions               string
}

func (s Scanner) Scan(generation uint64) (model.Inventory, error) {
	if generation == 0 {
		return model.Inventory{}, errors.New("generation must be non-zero")
	}
	root, err := filepath.Abs(s.Root)
	if err != nil {
		return model.Inventory{}, err
	}
	devicesRoot := filepath.Join(root, "sys", "bus", "pci", "devices")
	entries, err := os.ReadDir(devicesRoot)
	if err != nil {
		return model.Inventory{}, fmt.Errorf("read pci devices: %w", err)
	}
	inv := model.Inventory{Generation: generation, ObservedAt: s.now(), Functions: map[string]model.Function{}, Aliases: map[string]string{}}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		// Fixtures use underscores so the same tree is representable on Windows;
		// production Linux sysfs uses canonical colons.
		address := strings.ReplaceAll(entry.Name(), "_", ":")
		if err := validatePCIAddress(address); err != nil {
			return model.Inventory{}, err
		}
		fn, err := s.readFunction(root, filepath.Join(devicesRoot, entry.Name()), address, generation)
		if err != nil {
			return model.Inventory{}, fmt.Errorf("discover %s: %w", address, err)
		}
		if _, exists := inv.Functions[fn.ID]; exists {
			return model.Inventory{}, fmt.Errorf("duplicate function id %s", fn.ID)
		}
		inv.Functions[fn.ID] = fn
		for alias := range fn.Aliases {
			if prior := inv.Aliases[alias]; prior != "" {
				return model.Inventory{}, fmt.Errorf("alias %s used by %s and %s", alias, prior, fn.ID)
			}
			inv.Aliases[alias] = fn.ID
		}
	}
	if len(inv.Functions) == 0 {
		return model.Inventory{}, errors.New("no device functions discovered")
	}
	if err := inv.Validate(); err != nil {
		return model.Inventory{}, err
	}
	return inv, nil
}

func (s Scanner) readFunction(root, dir, address string, generation uint64) (model.Function, error) {
	read := func(name string) (string, error) {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(b)), nil
	}
	id, err := read("function_id")
	if err != nil {
		return model.Function{}, err
	}
	vendor, err := read("vendor")
	if err != nil {
		return model.Function{}, err
	}
	device, err := read("device")
	if err != nil {
		return model.Function{}, err
	}
	driver, err := read("driver")
	if err != nil {
		return model.Function{}, err
	}
	pf, err := read("physfn")
	if err != nil {
		return model.Function{}, err
	}
	vfRaw, err := read("vf_index")
	if err != nil {
		return model.Function{}, err
	}
	vf, err := strconv.Atoi(vfRaw)
	if err != nil {
		return model.Function{}, fmt.Errorf("vf_index: %w", err)
	}
	iommuRaw, err := read("iommu_group")
	if err != nil {
		return model.Function{}, err
	}
	iommu, err := strconv.Atoi(iommuRaw)
	if err != nil {
		return model.Function{}, fmt.Errorf("iommu_group: %w", err)
	}
	numaRaw, err := read("numa_node")
	if err != nil {
		return model.Function{}, err
	}
	numa, err := strconv.Atoi(numaRaw)
	if err != nil {
		return model.Function{}, fmt.Errorf("numa_node: %w", err)
	}
	healthRaw, err := read("health")
	if err != nil {
		return model.Function{}, err
	}
	nodes, err := readNodes(filepath.Join(dir, "nodes.json"), root)
	if err != nil {
		return model.Function{}, err
	}
	aliases, err := readAliases(filepath.Join(dir, "aliases"))
	if err != nil {
		return model.Function{}, err
	}
	fn := model.Function{ID: id, PCIAddress: address, Vendor: normalizeHex(vendor), Device: normalizeHex(device), Driver: driver, PF: pf, VFIndex: vf, IOMMUGroup: iommu, NUMANode: numa, Nodes: nodes, Aliases: aliases, Health: model.Health(healthRaw), Generation: generation}
	return fn, fn.Validate()
}

func readNodes(path, root string) ([]model.DeviceNode, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var raw []rawNode
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("decode nodes: %w", err)
	}
	out := make([]model.DeviceNode, 0, len(raw))
	seen := map[string]bool{}
	for _, n := range raw {
		if !filepath.IsAbs(n.Path) {
			return nil, fmt.Errorf("node path %q is not absolute", n.Path)
		}
		clean := filepath.Clean(n.Path)
		if clean != n.Path {
			return nil, fmt.Errorf("node path %q is not clean", n.Path)
		}
		if seen[n.Path] {
			return nil, fmt.Errorf("duplicate node %s", n.Path)
		}
		seen[n.Path] = true
		fixture := filepath.Join(root, "dev", filepath.FromSlash(strings.TrimPrefix(n.Path, "/dev/")))
		info, err := os.Stat(fixture)
		if err != nil {
			return nil, fmt.Errorf("node backing %s: %w", fixture, err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("node backing %s is directory", fixture)
		}
		perm := n.Permissions
		if perm == "" {
			perm = "rw"
		}
		container := n.ContainerPath
		if container == "" {
			container = n.Path
		}
		out = append(out, model.DeviceNode{Path: n.Path, ContainerPath: container, Type: n.Type, Major: n.Major, Minor: n.Minor, Permissions: perm})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func readAliases(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]string{}
	scan := bufio.NewScanner(io.LimitReader(f, 64<<10))
	for scan.Scan() {
		line := strings.TrimSpace(scan.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("bad alias line %q", line)
		}
		a, p := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
		if a == "" || !strings.HasPrefix(p, "/dev/") {
			return nil, fmt.Errorf("bad alias line %q", line)
		}
		out[a] = p
	}
	return out, scan.Err()
}

func validatePCIAddress(v string) error {
	parts := strings.Split(v, ":")
	if len(parts) != 3 || len(parts[0]) != 4 || len(parts[1]) != 2 || len(parts[2]) != 4 {
		return fmt.Errorf("invalid pci address %q", v)
	}
	for _, p := range parts {
		if _, err := strconv.ParseUint(strings.ReplaceAll(p, ".", ""), 16, 32); err != nil {
			return fmt.Errorf("invalid pci address %q", v)
		}
	}
	return nil
}
func normalizeHex(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	if strings.HasPrefix(v, "0x") {
		return v
	}
	return "0x" + v
}
func (s Scanner) now() time.Time {
	if s.Clock != nil {
		return s.Clock().UTC()
	}
	return time.Now().UTC()
}

type Snapshot struct {
	Version    int              `json:"version"`
	Generation uint64           `json:"generation"`
	ObservedAt time.Time        `json:"observed_at"`
	Functions  []model.Function `json:"functions"`
}

func EncodeSnapshot(w io.Writer, inv model.Inventory) error {
	if err := inv.Validate(); err != nil {
		return err
	}
	ids := model.SortedFunctionIDs(inv.Functions)
	list := make([]model.Function, 0, len(ids))
	for _, id := range ids {
		list = append(list, inv.Functions[id])
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(Snapshot{Version: 2, Generation: inv.Generation, ObservedAt: inv.ObservedAt, Functions: list})
}

func DecodeSnapshot(r io.Reader) (model.Inventory, error) {
	dec := json.NewDecoder(io.LimitReader(r, 16<<20))
	dec.DisallowUnknownFields()
	var snap Snapshot
	if err := dec.Decode(&snap); err != nil {
		return model.Inventory{}, err
	}
	if snap.Version != 2 {
		return model.Inventory{}, fmt.Errorf("unsupported snapshot version %d", snap.Version)
	}
	inv := model.Inventory{Generation: snap.Generation, ObservedAt: snap.ObservedAt, Functions: map[string]model.Function{}, Aliases: map[string]string{}}
	for _, f := range snap.Functions {
		if _, ok := inv.Functions[f.ID]; ok {
			return model.Inventory{}, fmt.Errorf("duplicate function %s", f.ID)
		}
		inv.Functions[f.ID] = f
		for a := range f.Aliases {
			if inv.Aliases[a] != "" {
				return model.Inventory{}, fmt.Errorf("duplicate alias %s", a)
			}
			inv.Aliases[a] = f.ID
		}
	}
	return inv, inv.Validate()
}
