package google

// Google / Antigravity 账号级独立设备指纹（一账号一指纹，永久跟号绑定）：
// 与桌面端 AIToolManager DeviceFingerprintService 4 元组严格同构：
//   - machineId:    UUID v4（小写连字符）
//   - macMachineId: 64 位小写随机十六进制
//   - devDeviceId:  UUID v4（同步写入 storage.serviceMachineId 与 state.vscdb telemetry.serviceMachineId）
//   - sqmId:        {UUID-V4-UPPER}
//
// 安全准则：
//   1. 新账号创建时自动生成全局唯一指纹，避免多个 Google 账号在桌面端共享同一机器指纹产生关联封号；
//   2. 已有本地老账号支持原样上报绑定（BindAccountDeviceProfile），默认拒绝覆盖已有指纹以防老号无故换指纹触发风控。

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// ErrDeviceProfileAlreadyBound 账号已绑定设备指纹且未显式 force 时返回，防止误覆盖老号指纹。
var ErrDeviceProfileAlreadyBound = errors.New("device profile already bound")

// ErrDeviceProfileConflict 目标设备指纹的任意标识已被其他 Google 账号占用时返回（即使 force=true 也硬拒，防关联封号）。
var ErrDeviceProfileConflict = errors.New("device profile already bound to another account")

// ErrInvalidDeviceProfile 设备指纹格式或长度校验不通过时返回。
var ErrInvalidDeviceProfile = errors.New("invalid device profile")

// DeviceProfile 与桌面端 storage.json / state.vscdb 同构的 4 元组设备指纹。
type DeviceProfile struct {
	MachineID    string `json:"machineId"`
	MacMachineID string `json:"macMachineId"`
	DevDeviceID  string `json:"devDeviceId"`
	SqmID        string `json:"sqmId"`
}

// GenerateDeviceProfile 生成一套全局唯一、符合 VSCode/Antigravity 格式规范的 4 元组设备指纹。
func GenerateDeviceProfile() DeviceProfile {
	var macBytes [32]byte
	_, _ = rand.Read(macBytes[:])
	return DeviceProfile{
		MachineID:    strings.ToLower(uuid.NewString()),
		MacMachineID: hex.EncodeToString(macBytes[:]),
		DevDeviceID:  strings.ToLower(uuid.NewString()),
		SqmID:        "{" + strings.ToUpper(uuid.NewString()) + "}",
	}
}

// Normalize 去除首尾空白。
func (p DeviceProfile) Normalize() DeviceProfile {
	return DeviceProfile{
		MachineID:    strings.TrimSpace(p.MachineID),
		MacMachineID: strings.TrimSpace(p.MacMachineID),
		DevDeviceID:  strings.TrimSpace(p.DevDeviceID),
		SqmID:        strings.TrimSpace(p.SqmID),
	}
}

// Equal 判断两份指纹是否完全一致（用于幂等绑定校验）。
func (p DeviceProfile) Equal(other DeviceProfile) bool {
	a, b := p.Normalize(), other.Normalize()
	return strings.EqualFold(a.MachineID, b.MachineID) &&
		strings.EqualFold(a.MacMachineID, b.MacMachineID) &&
		strings.EqualFold(a.DevDeviceID, b.DevDeviceID) &&
		strings.EqualFold(a.SqmID, b.SqmID)
}

// Overlaps 判断两份指纹是否共享任意核心设备标识（任一字段碰撞即存在关联封号风险）。
func (p DeviceProfile) Overlaps(other DeviceProfile) bool {
	a, b := p.Normalize(), other.Normalize()
	return strings.EqualFold(a.MachineID, b.MachineID) ||
		strings.EqualFold(a.MacMachineID, b.MacMachineID) ||
		strings.EqualFold(a.DevDeviceID, b.DevDeviceID) ||
		strings.EqualFold(a.SqmID, b.SqmID)
}

// ShortFingerprint 返回脱敏短摘要（供只读列表展示确认隔离性，不暴露完整指纹）。
func (p DeviceProfile) ShortFingerprint() string {
	id := strings.ReplaceAll(strings.TrimSpace(p.MachineID), "-", "")
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// ValidateDeviceProfile 严格校验 4 元组非空、长度安全且不含控制字符。
func ValidateDeviceProfile(p DeviceProfile) error {
	n := p.Normalize()
	fields := []struct {
		name string
		val  string
		min  int
		max  int
	}{
		{"machineId", n.MachineID, 8, 128},
		{"macMachineId", n.MacMachineID, 16, 128},
		{"devDeviceId", n.DevDeviceID, 8, 128},
		{"sqmId", n.SqmID, 8, 128},
	}
	for _, f := range fields {
		if len(f.val) < f.min || len(f.val) > f.max {
			return fmt.Errorf("%w: 设备指纹字段 %s 长度无效", ErrInvalidDeviceProfile, f.name)
		}
		for i := 0; i < len(f.val); i++ {
			c := f.val[i]
			if c <= 0x20 || c >= 0x7f {
				return fmt.Errorf("%w: 设备指纹字段 %s 包含非法字符", ErrInvalidDeviceProfile, f.name)
			}
		}
	}
	return nil
}

// ParseDeviceProfileJSON 安全解析存储的 JSON 字符串。
func ParseDeviceProfileJSON(raw *string) *DeviceProfile {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil
	}
	var p DeviceProfile
	if err := json.Unmarshal([]byte(*raw), &p); err != nil {
		return nil
	}
	p = p.Normalize()
	if ValidateDeviceProfile(p) != nil {
		return nil
	}
	return &p
}

// MarshalDeviceProfileJSON 序列化设备指纹为紧凑 JSON。
func MarshalDeviceProfileJSON(p DeviceProfile) (string, error) {
	n := p.Normalize()
	if err := ValidateDeviceProfile(n); err != nil {
		return "", err
	}
	b, err := json.Marshal(n)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// EnsureAccountDeviceProfile 确保指定 Google 账号已绑定专属设备指纹；若尚未绑定则在账号锁内生成并持久化。
func EnsureAccountDeviceProfile(ctx context.Context, writer, reader *sql.DB, accountID string) (DeviceProfile, bool, error) {
	var existing sql.NullString
	err := reader.QueryRowContext(ctx, `SELECT DeviceProfileJson FROM GoogleAccounts WHERE Id=? COLLATE NOCASE`, accountID).Scan(&existing)
	if err != nil {
		return DeviceProfile{}, false, err
	}
	if parsed := ParseDeviceProfileJSON(nullStrPtr(existing)); parsed != nil {
		return *parsed, false, nil
	}

	release, err := LockCredentials(ctx, accountID)
	if err != nil {
		return DeviceProfile{}, false, err
	}
	defer release()

	// 锁内经由 writer 双检（避免 WAL 读滞后导致并发首次租约生成两套不同指纹）。
	existing = sql.NullString{}
	if err := writer.QueryRowContext(ctx, `SELECT DeviceProfileJson FROM GoogleAccounts WHERE Id=? COLLATE NOCASE`, accountID).Scan(&existing); err != nil {
		return DeviceProfile{}, false, err
	}
	if parsed := ParseDeviceProfileJSON(nullStrPtr(existing)); parsed != nil {
		return *parsed, false, nil
	}

	generated := GenerateDeviceProfile()
	encoded, err := MarshalDeviceProfileJSON(generated)
	if err != nil {
		return DeviceProfile{}, false, err
	}
	if _, err := writer.ExecContext(ctx, `UPDATE GoogleAccounts SET DeviceProfileJson=? WHERE Id=? COLLATE NOCASE`, encoded, accountID); err != nil {
		return DeviceProfile{}, false, err
	}
	return generated, true, nil
}

// BindAccountDeviceProfile 将本地老号已有设备指纹绑定固化到 AI-Tool。
// 若账号已有不同指纹且 force=false，返回 ErrDeviceProfileAlreadyBound 防止误换老指纹；
// 若目标指纹任一标识已被其他 Google 账号占用，无论 force 与否均返回 ErrDeviceProfileConflict 防止多号关联封号。
func BindAccountDeviceProfile(ctx context.Context, writer, _ *sql.DB, accountID string, profile DeviceProfile, force bool) (updated bool, bound DeviceProfile, err error) {
	norm := profile.Normalize()
	if err := ValidateDeviceProfile(norm); err != nil {
		return false, DeviceProfile{}, err
	}

	release, err := LockCredentials(ctx, accountID)
	if err != nil {
		return false, DeviceProfile{}, err
	}
	defer release()

	tx, err := writer.BeginTx(ctx, nil)
	if err != nil {
		return false, DeviceProfile{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	var existing sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT DeviceProfileJson FROM GoogleAccounts WHERE Id=? COLLATE NOCASE`, accountID).Scan(&existing)
	if err != nil {
		return false, DeviceProfile{}, err
	}
	if cur := ParseDeviceProfileJSON(nullStrPtr(existing)); cur != nil {
		if cur.Equal(norm) {
			return false, *cur, nil
		}
		if !force {
			return false, *cur, ErrDeviceProfileAlreadyBound
		}
	}

	// 全局唯一性校验：在串行写事务内扫描其余 Google 账号，杜绝两个账号绑定到相同设备指纹。
	rows, err := tx.QueryContext(ctx, `SELECT DeviceProfileJson FROM GoogleAccounts
		WHERE Id<>? COLLATE NOCASE AND DeviceProfileJson IS NOT NULL AND trim(DeviceProfileJson)<>''`, accountID)
	if err != nil {
		return false, DeviceProfile{}, err
	}
	for rows.Next() {
		var otherRaw sql.NullString
		if err := rows.Scan(&otherRaw); err != nil {
			rows.Close()
			return false, DeviceProfile{}, err
		}
		if other := ParseDeviceProfileJSON(nullStrPtr(otherRaw)); other != nil && other.Overlaps(norm) {
			rows.Close()
			return false, DeviceProfile{}, ErrDeviceProfileConflict
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, DeviceProfile{}, err
	}
	rows.Close()

	encoded, err := MarshalDeviceProfileJSON(norm)
	if err != nil {
		return false, DeviceProfile{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE GoogleAccounts SET DeviceProfileJson=? WHERE Id=? COLLATE NOCASE`, encoded, accountID); err != nil {
		return false, DeviceProfile{}, err
	}
	if err := tx.Commit(); err != nil {
		return false, DeviceProfile{}, err
	}
	committed = true
	return true, norm, nil
}
