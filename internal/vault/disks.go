package vault

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"junkcloud/internal/cluster"
	"junkcloud/internal/crypt"
	"junkcloud/internal/provider"
)

// AddDisk oddaje sieci kolejny dysk tego komputera. Zaproszenie nie jest
// potrzebne: sieć zna już klucz skarbca.
func (v *Vault) AddDisk(ctx context.Context, name, path string, quota int64) error {
	v.disks.Lock()
	defer v.disks.Unlock()
	d := Disk{Provider: crypt.ID(), Name: strings.TrimSpace(name), Path: filepath.Clean(strings.TrimSpace(path)), Quota: quota}
	if d.Name == "" || len([]rune(d.Name)) > 30 {
		return errors.New("podaj nazwę dysku, najwyżej 30 znaków")
	}
	if err := CheckPath(d.Path, quota); err != nil {
		return err
	}
	dev, err := device(d.Path)
	if err != nil {
		return err
	}
	for _, o := range v.settings().disks() {
		if x, err := device(o.Path); err == nil && x == dev {
			return errors.New("ten folder leży na tym samym dysku co " + o.Path + ", więc awaria zabrałaby oba. Sprawdź, czy nowy dysk jest zamontowany, a jeśli chcesz tylko oddać więcej miejsca, zwiększ limit")
		}
	}
	if err := provider.InitLocal(d.Provider, d.Path, Root(d.Provider)); err != nil {
		return err
	}
	x, err := newDrive(d)
	if err != nil {
		return err
	}
	x.counted = true
	// Najpierw u siebie: serwer sprawdzi nowy dysk, gdy tylko go zapisze.
	v.mu.Lock()
	v.drives = append(v.drives, x)
	v.mu.Unlock()
	r, err := v.guest.AskDisk(ctx, cluster.DiskReq{Op: "add", ID: d.Provider, Name: d.Name})
	if err == nil {
		d.Name = r.Name
		if err = v.change(func(s *Settings) { s.More = append(s.More, d) }); err != nil {
			v.guest.AskDisk(ctx, cluster.DiskReq{Op: "leave", ID: d.Provider})
		}
	}
	if err != nil {
		v.forget(d.Provider)
	}
	return err
}

func (v *Vault) forget(id string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.drives = slices.DeleteFunc(slices.Clone(v.drives), func(x *drive) bool { return x.id == id })
}

// LeaveDisk wycofuje jeden dysk albo to odwołuje. Pusty i nieużywany znika od
// razu, z danymi czeka, aż sieć je przeniesie. Plików w folderze nie kasuje.
func (v *Vault) LeaveDisk(ctx context.Context, id string, on bool) (gone bool, err error) {
	v.disks.Lock()
	defer v.disks.Unlock()
	s := v.settings()
	if !slices.ContainsFunc(s.disks(), func(d Disk) bool { return d.Provider == id }) {
		return false, errors.New("nie ma takiego dysku")
	}
	if id == s.Provider {
		return false, errors.New("tego dysku nie da się wycofać osobno, użyj „Chcę zakończyć”")
	}
	op := "stay"
	if on {
		op = "leave"
	}
	r, err := v.guest.AskDisk(ctx, cluster.DiskReq{Op: op, ID: id})
	if err != nil {
		return false, err
	}
	err = v.change(func(s *Settings) {
		if r.Gone {
			s.More = slices.DeleteFunc(s.More, func(d Disk) bool { return d.Provider == id })
			return
		}
		for i := range s.More {
			if s.More[i].Provider == id {
				s.More[i].Leaving = on
			}
		}
	})
	if r.Gone && err == nil {
		v.forget(id)
	}
	return r.Gone, err
}

// SetQuota zmienia limit miejsca jednego dysku.
func (v *Vault) SetQuota(id string, quota int64) error {
	if quota < MinQuota {
		return errors.New("limit miejsca: co najmniej 1 GB")
	}
	if _, ok := v.settings().disk(id); !ok {
		return errors.New("nie ma takiego dysku")
	}
	return v.change(func(s *Settings) {
		if s.Provider == id {
			s.Quota = quota
		}
		for i := range s.More {
			if s.More[i].Provider == id {
				s.More[i].Quota = quota
			}
		}
	})
}
