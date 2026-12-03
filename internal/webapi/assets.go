package webapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/xuebkgithub/webssh/internal/asset"
	"github.com/xuebkgithub/webssh/internal/vault"
)

func (s *Server) unlockedVault() (*vault.Vault, error) {
	v := s.v()
	if v == nil || !v.Status().Unlocked {
		return nil, vault.ErrLocked
	}
	s.touch()
	return v, nil
}

func (s *Server) handleListAssets(w http.ResponseWriter, r *http.Request) error {
	v, err := s.unlockedVault()
	if err != nil {
		return err
	}
	items, err := v.Items()
	if err != nil {
		return err
	}
	assets := []asset.Asset{}
	unreadable := 0
	for _, it := range items {
		if it.Unreadable != "" {
			unreadable++
			continue
		}
		if a, ok := asset.FromItem(it); ok {
			if a.HostKey == "" {
				a.HostKey = s.hostKeys.get(a.ID)
			}
			assets = append(assets, a)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"assets": assets, "unreadable": unreadable})
	return nil
}

// assetInput 是新建和修改资产的请求体。密码、私钥、口令为 null 或缺省表示不改，
// 空字符串表示清除。
type assetInput struct {
	Name       *string `json:"name"`
	Host       *string `json:"host"`
	Port       *int    `json:"port"`
	Username   *string `json:"username"`
	FolderID   *string `json:"folderId"`
	Notes      *string `json:"notes"`
	Route      *string `json:"route"`
	ExitNode   *string `json:"exitNode"`
	HostKey    *string `json:"hostKey"`
	Password   *string `json:"password"`
	PrivateKey *string `json:"privateKey"`
	Passphrase *string `json:"passphrase"`
}

func (in assetInput) apply(a *asset.Asset) {
	set := func(dst *string, src *string) {
		if src != nil {
			*dst = *src
		}
	}
	set(&a.Name, in.Name)
	set(&a.Host, in.Host)
	set(&a.Username, in.Username)
	set(&a.FolderID, in.FolderID)
	set(&a.Notes, in.Notes)
	set(&a.Route, in.Route)
	set(&a.ExitNode, in.ExitNode)
	set(&a.HostKey, in.HostKey)
	set(&a.Password, in.Password)
	set(&a.PrivateKey, in.PrivateKey)
	set(&a.Passphrase, in.Passphrase)
	if in.Port != nil {
		a.Port = *in.Port
	}
	a.HostKey = strings.TrimSpace(a.HostKey)
	a.Host = strings.TrimSpace(a.Host)
}

func (s *Server) saveAsset(ctx context.Context, v *vault.Vault, it vault.Item, a asset.Asset) (asset.Asset, error) {
	if err := a.Validate(); err != nil {
		return asset.Asset{}, badRequest(err.Error())
	}
	a.Apply(&it)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	saved, err := v.SaveItem(ctx, it)
	if err != nil {
		if errors.Is(err, vault.ErrConflict) {
			v.Sync(ctx)
		}
		return asset.Asset{}, err
	}
	out, _ := asset.FromItem(saved)
	return out, nil
}

func (s *Server) handleCreateAsset(w http.ResponseWriter, r *http.Request) error {
	v, err := s.unlockedVault()
	if err != nil {
		return err
	}
	var in assetInput
	if err := readJSON(r, &in); err != nil {
		return err
	}
	a := asset.Asset{Port: 22, Route: asset.RouteAuto}
	in.apply(&a)
	out, err := s.saveAsset(r.Context(), v, vault.Item{}, a)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, out)
	return nil
}

func (s *Server) handleUpdateAsset(w http.ResponseWriter, r *http.Request) error {
	v, err := s.unlockedVault()
	if err != nil {
		return err
	}
	var in assetInput
	if err := readJSON(r, &in); err != nil {
		return err
	}
	it, err := v.Item(r.PathValue("id"))
	if err != nil {
		return err
	}
	a, ok := asset.FromItem(it)
	if !ok {
		return vault.ErrNotFound
	}
	before := a
	in.apply(&a)
	// 地址变了就不再是原来那台主机，已信任的公钥作废，下次连接重新确认。
	if (a.Host != before.Host || a.Port != before.Port) && in.HostKey == nil {
		a.HostKey = ""
	}
	out, err := s.saveAsset(r.Context(), v, it, a)
	if err != nil {
		return err
	}
	if a.Host != before.Host || a.Port != before.Port {
		s.hostKeys.set(a.ID, "")
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) handleDeleteAsset(w http.ResponseWriter, r *http.Request) error {
	v, err := s.unlockedVault()
	if err != nil {
		return err
	}
	id := r.PathValue("id")
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := v.TrashItem(ctx, id); err != nil {
		return err
	}
	s.hostKeys.set(id, "")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	return nil
}

func (s *Server) handleListFolders(w http.ResponseWriter, r *http.Request) error {
	v, err := s.unlockedVault()
	if err != nil {
		return err
	}
	folders, err := v.Folders()
	if err != nil {
		return err
	}
	out := make([]map[string]string, 0, len(folders))
	for _, f := range folders {
		out = append(out, map[string]string{"id": f.ID, "name": f.Name})
	}
	writeJSON(w, http.StatusOK, map[string]any{"folders": out})
	return nil
}

func (s *Server) saveFolder(w http.ResponseWriter, r *http.Request, id string) error {
	v, err := s.unlockedVault()
	if err != nil {
		return err
	}
	var in struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &in); err != nil {
		return err
	}
	if in.Name = strings.TrimSpace(in.Name); in.Name == "" {
		return badRequest("分组名称不能为空")
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	f, err := v.SaveFolder(ctx, id, in.Name)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": f.ID, "name": f.Name})
	return nil
}

func (s *Server) handleCreateFolder(w http.ResponseWriter, r *http.Request) error {
	return s.saveFolder(w, r, "")
}

func (s *Server) handleUpdateFolder(w http.ResponseWriter, r *http.Request) error {
	return s.saveFolder(w, r, r.PathValue("id"))
}

func (s *Server) handleDeleteFolder(w http.ResponseWriter, r *http.Request) error {
	v, err := s.unlockedVault()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := v.DeleteFolder(ctx, r.PathValue("id")); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	return nil
}
