package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"

	"gorm.io/gorm"
)

type HwidRequest struct {
	Hwid        string
	IP          string
	UserAgent   string
	DeviceOS    string
	OsVersion   string
	DeviceModel string
}

type HwidGateResult struct {
	Allowed           bool
	Blocked           bool
	Active            bool
	NotSupported      bool
	MaxDevicesReached bool
	LimitReached      bool
	Limit             int
	Registered        int
}

// HwidSlotStatus is the aggregate device-slot view exposed to subscribers:
// counters only, no hwid value or hash, no email, no device metadata.
type HwidSlotStatus struct {
	Active     bool `json:"active" example:"true"`
	Limit      int  `json:"limit" example:"2"`
	Registered int  `json:"registered" example:"1"`
	Remaining  int  `json:"remaining" example:"1"`
	Full       bool `json:"full" example:"false"`
}

const (
	minHwidLength         = 6
	hwidFingerprintLength = 12
)

var errClientHwidWriteNotSerialized = errors.New("client HWID write requires the serialized transaction")

var errHwidUnblockNoFreeSlot = errors.New("device limit reached: remove a device or raise the limit before unblocking this one")

type ClientHwidInfo struct {
	Id          int      `json:"id"`
	Blocked     bool     `json:"blocked"`
	FirstSeen   int64    `json:"firstSeen"`
	LastSeen    int64    `json:"lastSeen"`
	UserAgent   string   `json:"userAgent"`
	DeviceOS    string   `json:"deviceOs"`
	OsVersion   string   `json:"osVersion"`
	DeviceModel string   `json:"deviceModel"`
	Fingerprint string   `json:"fingerprint"`
	IP          string   `json:"ip"`
	Ips         []string `json:"ips"`
}

func hashHwid(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func shortHwidFingerprint(hash string) string {
	if len(hash) <= hwidFingerprintLength {
		return hash
	}
	return hash[:hwidFingerprintLength]
}

func trimHwidMeta(s string) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) > 512 {
		return string(r[:512])
	}
	return s
}

func normalizeHwidRequest(req HwidRequest) HwidRequest {
	return HwidRequest{
		Hwid:        strings.TrimSpace(req.Hwid),
		IP:          strings.TrimSpace(req.IP),
		UserAgent:   trimHwidMeta(req.UserAgent),
		DeviceOS:    trimHwidMeta(req.DeviceOS),
		OsVersion:   trimHwidMeta(req.OsVersion),
		DeviceModel: trimHwidMeta(req.DeviceModel),
	}
}

func mergeIps(existingIpsJson, newIP string) string {
	newIP = strings.TrimSpace(newIP)
	if newIP == "" {
		return existingIpsJson
	}
	var ips []string
	if existingIpsJson != "" {
		_ = json.Unmarshal([]byte(existingIpsJson), &ips)
	}
	for _, ip := range ips {
		if ip == newIP {
			data, _ := json.Marshal(ips)
			return string(data)
		}
	}
	ips = append(ips, newIP)
	data, _ := json.Marshal(ips)
	return string(data)
}

func parseIps(ipsJson, fallbackIP string) []string {
	var ips []string
	if ipsJson != "" {
		_ = json.Unmarshal([]byte(ipsJson), &ips)
	}
	if len(ips) == 0 && fallbackIP != "" {
		ips = []string{fallbackIP}
	}
	return ips
}

// The subscription body is built for disabled clients too, so an expired,
// depleted or suspended client must keep holding the limit of its subId.
func effectiveHwidLimitForSubID(tx *gorm.DB, subID string) (int, error) {
	var limit int
	err := tx.Model(&model.ClientRecord{}).
		Where("sub_id = ?", subID).
		Select("COALESCE(MAX(limit_hwid), 0)").
		Scan(&limit).Error
	return limit, err
}

// subIDHasEnabledClient separates "no device limit" from "no such subscription":
// effectiveHwidLimitForSubID yields 0 for both.
func subIDHasEnabledClient(tx *gorm.DB, subID string) (bool, error) {
	var enabled int64
	err := tx.Model(&model.ClientRecord{}).
		Where("sub_id = ? AND enable = ?", subID, true).
		Count(&enabled).Error
	return enabled > 0, err
}

func (s *ClientService) EnforceHwidForSubID(subID string, req HwidRequest) (HwidGateResult, error) {
	var res HwidGateResult
	subID = strings.TrimSpace(subID)
	if subID == "" {
		res.Allowed = true
		return res, nil
	}

	db := database.GetDB()
	limit, err := effectiveHwidLimitForSubID(db, subID)
	if err != nil {
		return res, err
	}
	req = normalizeHwidRequest(req)
	// Bans are independent of the registration limit, including limit == 0.
	if len(req.Hwid) >= minHwidLength {
		var blocked int64
		if err := db.Model(&model.ClientHwid{}).
			Where("sub_id = ? AND hwid_hash = ? AND blocked = ?", subID, hashHwid(req.Hwid), true).
			Count(&blocked).Error; err != nil {
			return res, err
		}
		if blocked > 0 {
			return HwidGateResult{Active: true, Blocked: true, Limit: limit}, nil
		}
	}
	if limit <= 0 {
		if len(req.Hwid) < minHwidLength && req.IP == "" {
			return HwidGateResult{Allowed: true}, nil
		}
		// The gate runs before the sub lookup; a subId no client owns gets no row.
		known, err := subIDHasEnabledClient(db, subID)
		if err != nil {
			return res, err
		}
		// A limit set since the read above sends the request through the gate below.
		if !known || trackUnlimitedHwid(db, subID, req) {
			return HwidGateResult{Allowed: true}, nil
		}
	}

	res.Active = true
	res.Limit = limit
	if len(req.Hwid) < minHwidLength {
		res.NotSupported = true
		return res, nil
	}
	hwidHash := hashHwid(req.Hwid)

	err = db.Transaction(func(tx *gorm.DB) error {
		limit, err := effectiveHwidLimitForSubID(tx, subID)
		if err != nil {
			return err
		}
		if limit <= 0 {
			res = HwidGateResult{Allowed: true}
			return nil
		}
		res.Active = true
		res.Limit = limit
		now := time.Now().UnixMilli()
		var existing model.ClientHwid
		err = tx.Where("sub_id = ? AND hwid_hash = ?", subID, hwidHash).First(&existing).Error
		if err == nil {
			if existing.Blocked {
				res.Blocked = true
				return nil
			}
			updates := map[string]any{
				"last_seen": now, "user_agent": req.UserAgent, "device_os": req.DeviceOS, "os_version": req.OsVersion, "device_model": req.DeviceModel,
			}
			if req.IP != "" {
				updates["ip"] = req.IP
				updates["ips"] = mergeIps(existing.Ips, req.IP)
			}
			if err := tx.Model(&model.ClientHwid{}).Where("id = ?", existing.Id).Updates(updates).Error; err != nil {
				return err
			}
			var count int64
			if err := tx.Model(&model.ClientHwid{}).Where("sub_id = ? AND blocked = ?", subID, false).Count(&count).Error; err != nil {
				return err
			}
			res.Allowed = true
			res.Registered = int(count)
			res.LimitReached = count >= int64(limit)
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		var count int64
		if err := tx.Model(&model.ClientHwid{}).Where("sub_id = ? AND blocked = ?", subID, false).Count(&count).Error; err != nil {
			return err
		}
		res.Registered = int(count)
		if count >= int64(limit) {
			res.MaxDevicesReached = true
			res.LimitReached = true
			return nil
		}
		ipsJson := ""
		if req.IP != "" {
			data, _ := json.Marshal([]string{req.IP})
			ipsJson = string(data)
		}
		if err := tx.Create(&model.ClientHwid{SubID: subID, HwidHash: hwidHash, FirstSeen: now, LastSeen: now, UserAgent: req.UserAgent, DeviceOS: req.DeviceOS, OsVersion: req.OsVersion, DeviceModel: req.DeviceModel, IP: req.IP, Ips: ipsJson}).Error; err != nil {
			return err
		}
		res.Allowed = true
		res.Registered = int(count) + 1
		res.LimitReached = res.Registered >= limit
		return nil
	})
	return res, err
}

// trackUnlimitedHwid lists devices of a sub with no HWID limit in the panel. It is
// best-effort: a failed write must not deny a subscription nothing restricts.
// False means the sub has a limit by now and no row was written.
func trackUnlimitedHwid(db *gorm.DB, subID string, req HwidRequest) bool {
	hwidHash := ""
	if len(req.Hwid) >= minHwidLength {
		hwidHash = hashHwid(req.Hwid)
	} else if req.IP != "" {
		hwidHash = hashHwid("ip:" + req.IP)
	} else {
		return true
	}

	limited := false
	now := time.Now().UnixMilli()
	err := db.Transaction(func(tx *gorm.DB) error {
		// A row landing behind setClientLimitHwidByEmailTx's trim would stay registered
		// above the limit, so the caller's read does not count here.
		limit, err := effectiveHwidLimitForSubID(tx, subID)
		if err != nil {
			return err
		}
		if limited = limit > 0; limited {
			return nil
		}

		var existing model.ClientHwid
		err = tx.Where("sub_id = ? AND hwid_hash = ?", subID, hwidHash).First(&existing).Error
		if err == nil {
			updates := map[string]any{
				"last_seen": now,
			}
			if req.UserAgent != "" {
				updates["user_agent"] = req.UserAgent
			}
			if req.DeviceOS != "" {
				updates["device_os"] = req.DeviceOS
			}
			if req.OsVersion != "" {
				updates["os_version"] = req.OsVersion
			}
			if req.DeviceModel != "" {
				updates["device_model"] = req.DeviceModel
			}
			if req.IP != "" {
				updates["ip"] = req.IP
				updates["ips"] = mergeIps(existing.Ips, req.IP)
			}
			return tx.Model(&model.ClientHwid{}).Where("id = ?", existing.Id).Updates(updates).Error
		}

		ipsJson := ""
		if req.IP != "" {
			data, _ := json.Marshal([]string{req.IP})
			ipsJson = string(data)
		}
		newRec := model.ClientHwid{
			SubID:       subID,
			HwidHash:    hwidHash,
			FirstSeen:   now,
			LastSeen:    now,
			UserAgent:   req.UserAgent,
			DeviceOS:    req.DeviceOS,
			OsVersion:   req.OsVersion,
			DeviceModel: req.DeviceModel,
			IP:          req.IP,
			Ips:         ipsJson,
		}
		return tx.Create(&newRec).Error
	})
	if err != nil {
		logger.Warning("track HWID for unlimited subscription failed:", err)
	}
	return !limited
}

func (s *ClientService) TrackSubscriptionAccess(subID string, req HwidRequest) error {
	subID = strings.TrimSpace(subID)
	if subID == "" {
		return nil
	}
	req = normalizeHwidRequest(req)
	if len(req.Hwid) < minHwidLength && req.IP == "" {
		return nil
	}
	trackUnlimitedHwid(database.GetDB(), subID, req)
	return nil
}

// HwidLimitActiveForSubID is SELECT-only and shares the gate's limit query: true
// means EnforceHwidForSubID hands this subscription to registered devices only.
func (s *ClientService) HwidLimitActiveForSubID(subID string) (bool, error) {
	subID = strings.TrimSpace(subID)
	if subID == "" {
		return false, nil
	}
	limit, err := effectiveHwidLimitForSubID(database.GetDB(), subID)
	return limit > 0, err
}

// HwidSlotStatusForSubID is SELECT-only: it must never write client_hwids or
// last_seen. It shares the gate's limit query, so limit == limit enforced.
func (s *ClientService) HwidSlotStatusForSubID(subID string) (status HwidSlotStatus, found bool, err error) {
	subID = strings.TrimSpace(subID)
	if subID == "" {
		return status, false, nil
	}

	db := database.GetDB()
	known, err := subIDHasEnabledClient(db, subID)
	if err != nil || !known {
		return status, false, err
	}

	limit, err := effectiveHwidLimitForSubID(db, subID)
	if err != nil {
		return status, false, err
	}
	if limit <= 0 {
		return status, true, nil
	}

	var registered int64
	if err := db.Model(&model.ClientHwid{}).Where("sub_id = ? AND blocked = ?", subID, false).Count(&registered).Error; err != nil {
		return status, false, err
	}
	status.Active = true
	status.Limit = limit
	status.Registered = int(registered)
	status.Remaining = max(limit-status.Registered, 0)
	status.Full = status.Registered >= limit
	return status, true, nil
}

func (s *ClientService) ListClientHwids(email string) ([]ClientHwidInfo, error) {
	rec, err := s.GetRecordByEmail(nil, email)
	if err != nil {
		return nil, err
	}
	subID := strings.TrimSpace(rec.SubID)
	if subID == "" {
		return nil, nil
	}
	var rows []model.ClientHwid
	if err := database.GetDB().
		Where("sub_id = ?", subID).
		Order("last_seen DESC").
		Order("id DESC").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]ClientHwidInfo, 0, len(rows))
	for _, r := range rows {
		ips := parseIps(r.Ips, r.IP)
		out = append(out, ClientHwidInfo{
			Id:          r.Id,
			Blocked:     r.Blocked,
			FirstSeen:   r.FirstSeen,
			LastSeen:    r.LastSeen,
			UserAgent:   r.UserAgent,
			DeviceOS:    r.DeviceOS,
			OsVersion:   r.OsVersion,
			DeviceModel: r.DeviceModel,
			Fingerprint: shortHwidFingerprint(r.HwidHash),
			IP:          r.IP,
			Ips:         ips,
		})
	}
	return out, nil
}

func (s *ClientService) ClearClientHwids(email string) error {
	rec, err := s.GetRecordByEmail(nil, email)
	if err != nil {
		return err
	}
	subID := strings.TrimSpace(rec.SubID)
	if subID == "" {
		return nil
	}
	// Clearing the registration log must not silently revoke device bans.
	return database.GetDB().Where("sub_id = ? AND blocked = ?", subID, false).Delete(&model.ClientHwid{}).Error
}

// DeleteClientHwid removes one device, scoped to the client's sub_id: ids
// are a global auto-increment, so an id outside this subscription won't match.
func (s *ClientService) DeleteClientHwid(email string, id int) error {
	rec, err := s.GetRecordByEmail(nil, email)
	if err != nil {
		return err
	}
	subID := strings.TrimSpace(rec.SubID)
	if subID == "" {
		return errors.New("client has no subscription id")
	}
	res := database.GetDB().Where("sub_id = ? AND id = ? AND blocked = ?", subID, id, false).Delete(&model.ClientHwid{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return errors.New("device not found or blocked; unblock it before removing")
	}
	return nil
}

// SetClientHwidBlocked keeps the registration as a persistent ban scoped to
// this subscription. Banned devices do not consume registration slots.
func (s *ClientService) SetClientHwidBlocked(email string, id int, blocked bool) error {
	return runSerializedTx(func(tx *gorm.DB) error {
		var rec model.ClientRecord
		if err := tx.Where("email = ?", email).First(&rec).Error; err != nil {
			return err
		}
		subID := strings.TrimSpace(rec.SubID)
		if subID == "" {
			return errors.New("client has no subscription id")
		}
		if !blocked {
			if err := requireFreeHwidSlotToUnblock(tx, subID, id); err != nil {
				return err
			}
		}
		res := tx.Model(&model.ClientHwid{}).
			Where("sub_id = ? AND id = ?", subID, id).
			Update("blocked", blocked)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return errors.New("device not found")
		}
		return nil
	})
}

// A banned device holds no slot, so lifting its ban needs one: registered devices
// must never exceed the limit, and nothing trims after an unblock.
func requireFreeHwidSlotToUnblock(tx *gorm.DB, subID string, id int) error {
	limit, err := effectiveHwidLimitForSubID(tx, subID)
	if err != nil || limit <= 0 {
		return err
	}
	var banned int64
	if err := tx.Model(&model.ClientHwid{}).Where("sub_id = ? AND id = ? AND blocked = ?", subID, id, true).Count(&banned).Error; err != nil {
		return err
	}
	if banned == 0 {
		return nil
	}
	var registered int64
	if err := tx.Model(&model.ClientHwid{}).Where("sub_id = ? AND blocked = ?", subID, false).Count(&registered).Error; err != nil {
		return err
	}
	if registered >= int64(limit) {
		return errHwidUnblockNoFreeSlot
	}
	return nil
}

// Serialize the limit write and trim with SyncInbound and client deletion.
func (s *ClientService) setClientLimitHwidByEmail(email string, limit int) error {
	return runSerializedTx(func(tx *gorm.DB) error {
		return s.setClientLimitHwidByEmailTx(tx, email, limit)
	})
}

func (s *ClientService) setClientLimitHwidByEmailTx(tx *gorm.DB, email string, limit int) error {
	if !isSerializedTx(tx) {
		return errClientHwidWriteNotSerialized
	}
	if limit < 0 {
		limit = 0
	}
	var rec model.ClientRecord
	if err := tx.Where("email = ?", email).First(&rec).Error; err != nil {
		return err
	}
	if err := tx.Model(&model.ClientRecord{}).Where("id = ?", rec.Id).UpdateColumn("limit_hwid", limit).Error; err != nil {
		return err
	}
	subID := strings.TrimSpace(rec.SubID)
	if subID == "" {
		return nil
	}
	effective, err := effectiveHwidLimitForSubID(tx, subID)
	if err != nil {
		return err
	}
	return trimClientHwidsForSubID(tx, subID, effective)
}

func trimClientHwidsForSubID(tx *gorm.DB, subID string, limit int) error {
	subID = strings.TrimSpace(subID)
	if subID == "" || limit <= 0 {
		return nil
	}
	var keep []int
	if err := tx.Model(&model.ClientHwid{}).
		Where("sub_id = ? AND blocked = ?", subID, false).
		Order("last_seen DESC").
		Order("id DESC").
		Limit(limit).
		Pluck("id", &keep).Error; err != nil {
		return err
	}
	if len(keep) == 0 {
		return tx.Where("sub_id = ? AND blocked = ?", subID, false).Delete(&model.ClientHwid{}).Error
	}
	return tx.Where("sub_id = ? AND blocked = ? AND id NOT IN ?", subID, false, keep).Delete(&model.ClientHwid{}).Error
}

func clearClientHwidsBySubIDTx(tx *gorm.DB, subIDs ...string) error {
	if !isSerializedTx(tx) {
		return errClientHwidWriteNotSerialized
	}
	clean := make([]string, 0, len(subIDs))
	seen := map[string]struct{}{}
	for _, subID := range subIDs {
		subID = strings.TrimSpace(subID)
		if subID == "" {
			continue
		}
		if _, ok := seen[subID]; ok {
			continue
		}
		seen[subID] = struct{}{}
		clean = append(clean, subID)
	}
	for _, batch := range chunkStrings(clean, sqlInChunk) {
		if err := tx.Where("sub_id IN ?", batch).Delete(&model.ClientHwid{}).Error; err != nil {
			return err
		}
	}
	return nil
}

type DeviceAnalyticsSubscription struct {
	SubID       string   `json:"subId"`
	Emails      []string `json:"emails"`
	UUIDs       []string `json:"uuids"`
	DeviceCount int      `json:"deviceCount"`
	DeviceKeys  []string `json:"deviceKeys"`
	SharedCount int      `json:"sharedCount"`
}

type DeviceAnalyticsDevice struct {
	Key         string   `json:"key"`
	Fingerprint string   `json:"fingerprint"`
	DeviceModel string   `json:"deviceModel"`
	DeviceOS    string   `json:"deviceOs"`
	OsVersion   string   `json:"osVersion"`
	UserAgent   string   `json:"userAgent"`
	IP          string   `json:"ip"`
	Ips         []string `json:"ips"`
	FirstSeen   int64    `json:"firstSeen"`
	LastSeen    int64    `json:"lastSeen"`
	SubIDs      []string `json:"subIds"`
	Emails      []string `json:"emails"`
	IsShared    bool     `json:"isShared"`
}

type DeviceAnalyticsStats struct {
	TotalSubscriptions int `json:"totalSubscriptions"`
	TotalDevices       int `json:"totalDevices"`
	SharedDevices      int `json:"sharedDevices"`
	TotalIntersections int `json:"totalIntersections"`
}

type DeviceAnalyticsData struct {
	Stats         DeviceAnalyticsStats          `json:"stats"`
	Subscriptions []DeviceAnalyticsSubscription `json:"subscriptions"`
	Devices       []DeviceAnalyticsDevice       `json:"devices"`
}

func (s *ClientService) GetDeviceAnalytics() (*DeviceAnalyticsData, error) {
	db := database.GetDB()

	var clientRecords []model.ClientRecord
	if err := db.Where("sync_orphaned_at = 0").Order("id ASC").Find(&clientRecords).Error; err != nil {
		return nil, err
	}

	var hwidRows []model.ClientHwid
	if err := db.Order("last_seen DESC").Order("id DESC").Find(&hwidRows).Error; err != nil {
		return nil, err
	}

	subOrder := make([]string, 0)
	subToEmails := make(map[string][]string)
	subToUUIDs := make(map[string][]string)
	subToDeviceKeys := make(map[string][]string)

	for _, c := range clientRecords {
		sub := strings.TrimSpace(c.SubID)
		if sub == "" {
			continue
		}
		if _, exists := subToEmails[sub]; !exists {
			subOrder = append(subOrder, sub)
			subToEmails[sub] = make([]string, 0, 1)
			subToUUIDs[sub] = make([]string, 0, 1)
			subToDeviceKeys[sub] = make([]string, 0)
		}
		if c.Email != "" && !sliceContains(subToEmails[sub], c.Email) {
			subToEmails[sub] = append(subToEmails[sub], c.Email)
		}
		if c.UUID != "" && !sliceContains(subToUUIDs[sub], c.UUID) {
			subToUUIDs[sub] = append(subToUUIDs[sub], c.UUID)
		}
	}

	deviceMap := make(map[string]*DeviceAnalyticsDevice)
	deviceOrder := make([]string, 0)

	for _, r := range hwidRows {
		subID := strings.TrimSpace(r.SubID)
		hwidKey := strings.TrimSpace(r.HwidHash)
		if hwidKey == "" {
			hwidKey = "id-" + strings.TrimSpace(r.IP) + "-" + strings.TrimSpace(r.DeviceModel)
			if hwidKey == "id--" {
				continue
			}
		}

		dev, exists := deviceMap[hwidKey]
		if !exists {
			deviceOrder = append(deviceOrder, hwidKey)
			ips := parseIps(r.Ips, r.IP)
			fp := shortHwidFingerprint(r.HwidHash)
			if fp == "" {
				fp = hwidKey
				if len(fp) > 16 {
					fp = fp[:16]
				}
			}
			dev = &DeviceAnalyticsDevice{
				Key:         hwidKey,
				Fingerprint: fp,
				DeviceModel: r.DeviceModel,
				DeviceOS:    r.DeviceOS,
				OsVersion:   r.OsVersion,
				UserAgent:   r.UserAgent,
				IP:          r.IP,
				Ips:         ips,
				FirstSeen:   r.FirstSeen,
				LastSeen:    r.LastSeen,
				SubIDs:      make([]string, 0, 1),
				Emails:      make([]string, 0, 1),
			}
			deviceMap[hwidKey] = dev
		} else {
			if r.FirstSeen < dev.FirstSeen && r.FirstSeen > 0 {
				dev.FirstSeen = r.FirstSeen
			}
			if r.LastSeen > dev.LastSeen {
				dev.LastSeen = r.LastSeen
			}
			if dev.DeviceModel == "" && r.DeviceModel != "" {
				dev.DeviceModel = r.DeviceModel
			}
			if dev.DeviceOS == "" && r.DeviceOS != "" {
				dev.DeviceOS = r.DeviceOS
			}
			if dev.IP == "" && r.IP != "" {
				dev.IP = r.IP
			}
			for _, ip := range parseIps(r.Ips, r.IP) {
				if !sliceContains(dev.Ips, ip) {
					dev.Ips = append(dev.Ips, ip)
				}
			}
		}

		if subID != "" {
			if !sliceContains(dev.SubIDs, subID) {
				dev.SubIDs = append(dev.SubIDs, subID)
			}
			if _, ok := subToDeviceKeys[subID]; ok {
				if !sliceContains(subToDeviceKeys[subID], hwidKey) {
					subToDeviceKeys[subID] = append(subToDeviceKeys[subID], hwidKey)
				}
			} else {
				subOrder = append(subOrder, subID)
				subToEmails[subID] = make([]string, 0)
				subToUUIDs[subID] = make([]string, 0)
				subToDeviceKeys[subID] = []string{hwidKey}
			}
		}
	}

	sharedDevices := 0
	for _, key := range deviceOrder {
		dev := deviceMap[key]
		for _, sub := range dev.SubIDs {
			for _, email := range subToEmails[sub] {
				if !sliceContains(dev.Emails, email) {
					dev.Emails = append(dev.Emails, email)
				}
			}
		}
		if len(dev.SubIDs) > 1 || len(dev.Emails) > 1 {
			dev.IsShared = true
			sharedDevices++
		}
	}

	subscriptions := make([]DeviceAnalyticsSubscription, 0, len(subOrder))
	for _, sub := range subOrder {
		keys := subToDeviceKeys[sub]
		sharedInSub := 0
		for _, k := range keys {
			if dev, ok := deviceMap[k]; ok && dev.IsShared {
				sharedInSub++
			}
		}
		subscriptions = append(subscriptions, DeviceAnalyticsSubscription{
			SubID:       sub,
			Emails:      subToEmails[sub],
			UUIDs:       subToUUIDs[sub],
			DeviceCount: len(keys),
			DeviceKeys:  keys,
			SharedCount: sharedInSub,
		})
	}

	devices := make([]DeviceAnalyticsDevice, 0, len(deviceOrder))
	for _, key := range deviceOrder {
		devices = append(devices, *deviceMap[key])
	}

	stats := DeviceAnalyticsStats{
		TotalSubscriptions: len(subscriptions),
		TotalDevices:       len(devices),
		SharedDevices:      sharedDevices,
		TotalIntersections: sharedDevices,
	}

	return &DeviceAnalyticsData{
		Stats:         stats,
		Subscriptions: subscriptions,
		Devices:       devices,
	}, nil
}

func sliceContains(s []string, val string) bool {
	for _, item := range s {
		if item == val {
			return true
		}
	}
	return false
}
