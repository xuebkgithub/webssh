package vault

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// Bitwarden 条目类型。
const (
	CipherLogin      = 1
	CipherSecureNote = 2
)

// Bitwarden 自定义字段类型。
const (
	FieldText    = 0
	FieldHidden  = 1
	FieldBoolean = 2
	FieldLinked  = 3
)

// Field 是条目的一个自定义字段（明文）。
type Field struct {
	Type     int
	Name     string
	Value    string
	LinkedID *int
}

// Folder 是一个文件夹（明文名称）。
type Folder struct {
	ID   string
	Name string
}

// Item 是解密后的条目。只暴露 WebSSH 用到的部分，其余内容在修改时原样保留。
type Item struct {
	ID             string
	Type           int
	FolderID       string
	OrganizationID string
	Name           string
	Notes          string
	Username       string
	Password       string
	URIs           []string
	Fields         []Field
	RevisionDate   string
	Deleted        bool
	// Unreadable 非空表示条目无法读取（原因），此时其余明文字段为空。
	Unreadable string

	raw map[string]json.RawMessage
	key SymmetricKey
}

// Field 返回指定名称的第一个自定义字段的值。
func (it *Item) Field(name string) (string, bool) {
	for _, f := range it.Fields {
		if f.Name == name {
			return f.Value, true
		}
	}
	return "", false
}

// SetField 设置自定义字段；不存在则追加。
func (it *Item) SetField(name, value string, typ int) {
	for i := range it.Fields {
		if it.Fields[i].Name == name {
			it.Fields[i].Value = value
			it.Fields[i].Type = typ
			return
		}
	}
	it.Fields = append(it.Fields, Field{Type: typ, Name: name, Value: value})
}

// RemoveField 删除指定名称的自定义字段。
func (it *Item) RemoveField(name string) {
	it.Fields = slices.DeleteFunc(it.Fields, func(f Field) bool { return f.Name == name })
}

type wireURI struct {
	URI *string `json:"uri"`
}

type wireLogin struct {
	Username *string   `json:"username"`
	Password *string   `json:"password"`
	URIs     []wireURI `json:"uris"`
}

type wireField struct {
	Type     int     `json:"type"`
	Name     *string `json:"name"`
	Value    *string `json:"value"`
	LinkedID *int    `json:"linkedId"`
}

type wireCipher struct {
	ID             string      `json:"id"`
	Type           int         `json:"type"`
	FolderID       *string     `json:"folderId"`
	OrganizationID *string     `json:"organizationId"`
	Key            *string     `json:"key"`
	Name           *string     `json:"name"`
	Notes          *string     `json:"notes"`
	Login          *wireLogin  `json:"login"`
	Fields         []wireField `json:"fields"`
	RevisionDate   string      `json:"revisionDate"`
	DeletedDate    *string     `json:"deletedDate"`
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// decryptItem 解密一条条目。任何字段解不开都会把整条标记为无法读取，
// 不返回部分内容。
func decryptItem(userKey SymmetricKey, rawCipher json.RawMessage) Item {
	var w wireCipher
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rawCipher, &w); err != nil {
		return Item{Unreadable: "条目格式错误"}
	}
	_ = json.Unmarshal(rawCipher, &raw)
	it := Item{
		ID:             w.ID,
		Type:           w.Type,
		FolderID:       deref(w.FolderID),
		OrganizationID: deref(w.OrganizationID),
		RevisionDate:   w.RevisionDate,
		Deleted:        w.DeletedDate != nil,
		raw:            raw,
	}
	fail := func(err error) Item {
		reason := "解密失败"
		switch {
		case errors.Is(err, ErrUnsupportedEncType):
			reason = "不支持的加密格式"
		case errors.Is(err, ErrMACMismatch):
			reason = "密文校验失败"
		}
		return Item{ID: it.ID, Type: it.Type, FolderID: it.FolderID, OrganizationID: it.OrganizationID,
			RevisionDate: it.RevisionDate, Deleted: it.Deleted, Unreadable: reason, raw: raw}
	}
	if it.OrganizationID != "" {
		it.Unreadable = "组织条目，暂不支持"
		return it
	}
	key := userKey
	if k := deref(w.Key); k != "" {
		kb, err := userKey.Decrypt(k)
		if err != nil {
			return fail(err)
		}
		if key, err = NewSymmetricKey(kb); err != nil {
			return fail(err)
		}
	}
	it.key = key
	dec := func(s *string) (string, error) {
		if s == nil || *s == "" {
			return "", nil
		}
		return key.DecryptString(*s)
	}
	var err error
	if it.Name, err = dec(w.Name); err != nil {
		return fail(err)
	}
	if it.Notes, err = dec(w.Notes); err != nil {
		return fail(err)
	}
	if w.Login != nil {
		if it.Username, err = dec(w.Login.Username); err != nil {
			return fail(err)
		}
		if it.Password, err = dec(w.Login.Password); err != nil {
			return fail(err)
		}
		for _, u := range w.Login.URIs {
			s, err := dec(u.URI)
			if err != nil {
				return fail(err)
			}
			it.URIs = append(it.URIs, s)
		}
	}
	for _, f := range w.Fields {
		name, err := dec(f.Name)
		if err != nil {
			return fail(err)
		}
		value, err := dec(f.Value)
		if err != nil {
			return fail(err)
		}
		it.Fields = append(it.Fields, Field{Type: f.Type, Name: name, Value: value, LinkedID: f.LinkedID})
	}
	return it
}

// passthroughKeys 是修改条目时从服务器副本原样带回的字段，避免丢掉
// WebSSH 不处理的内容（密码历史、通行密钥、其他类型的数据等）。
var passthroughKeys = []string{
	"organizationId", "key", "favorite", "reprompt", "passwordHistory",
	"card", "identity", "secureNote", "sshKey", "archivedDate",
}

// buildCipherRequest 生成新建或修改条目的请求体。base 是服务器上的原条目，
// 新建时为 nil。key 是该条目的有效密钥。
func buildCipherRequest(key SymmetricKey, base map[string]json.RawMessage, old *Item, it Item) (map[string]any, error) {
	enc := func(s string) (any, error) {
		if s == "" {
			return nil, nil
		}
		return key.EncryptString(s)
	}
	req := map[string]any{"type": it.Type, "favorite": false, "reprompt": 0}
	for _, k := range passthroughKeys {
		if v, ok := base[k]; ok {
			req[k] = v
		}
	}
	if it.FolderID != "" {
		req["folderId"] = it.FolderID
	} else {
		req["folderId"] = nil
	}
	var err error
	if req["name"], err = enc(it.Name); err != nil {
		return nil, err
	}
	if req["notes"], err = enc(it.Notes); err != nil {
		return nil, err
	}

	switch it.Type {
	case CipherLogin:
		login := map[string]any{}
		var oldURIs []json.RawMessage
		if rawLogin, ok := base["login"]; ok {
			var keep map[string]json.RawMessage
			if json.Unmarshal(rawLogin, &keep) == nil {
				for k, v := range keep {
					login[k] = v
				}
				_ = json.Unmarshal(keep["uris"], &oldURIs)
			}
		}
		// 旧版响应里的冗余字段，请求里不需要。
		delete(login, "uri")
		if login["username"], err = enc(it.Username); err != nil {
			return nil, err
		}
		if login["password"], err = enc(it.Password); err != nil {
			return nil, err
		}
		uris := make([]any, 0, len(it.URIs))
		for i, u := range it.URIs {
			// 地址没变的保留原样（含匹配方式）。
			if old != nil && i < len(old.URIs) && i < len(oldURIs) && old.URIs[i] == u {
				uris = append(uris, oldURIs[i])
				continue
			}
			encURI, err := key.EncryptString(u)
			if err != nil {
				return nil, err
			}
			// 官方客户端会校验地址的校验和，缺失时可能丢弃该地址。
			sum := sha256.Sum256([]byte(u))
			encSum, err := key.EncryptString(base64.StdEncoding.EncodeToString(sum[:]))
			if err != nil {
				return nil, err
			}
			uris = append(uris, map[string]any{"uri": encURI, "uriChecksum": encSum, "match": nil})
		}
		login["uris"] = uris
		req["login"] = login
	case CipherSecureNote:
		if _, ok := req["secureNote"]; !ok {
			req["secureNote"] = map[string]any{"type": 0}
		}
	default:
		return nil, fmt.Errorf("vault: 不支持写入类型 %d 的条目", it.Type)
	}

	fields := make([]any, 0, len(it.Fields))
	for _, f := range it.Fields {
		name, err := enc(f.Name)
		if err != nil {
			return nil, err
		}
		value, err := enc(f.Value)
		if err != nil {
			return nil, err
		}
		fields = append(fields, map[string]any{"type": f.Type, "name": name, "value": value, "linkedId": f.LinkedID})
	}
	req["fields"] = fields
	if old != nil && old.RevisionDate != "" {
		req["lastKnownRevisionDate"] = old.RevisionDate
	}
	return req, nil
}
