package db

import "database/sql"

// Settings is a tiny key-value store for global app config the UI toggles at
// runtime (e.g. traffic_capture). Missing keys fall back to caller defaults.

// GetSetting returns the stored value and ok=false when the key is unset.
func (d *DB) GetSetting(key string) (value string, ok bool, err error) {
	if v, ok, hit := d.meta.getSetting(key); hit {
		return v, ok, nil
	}
	type settingRes struct {
		val string
		ok  bool
	}
	res, err := d.meta.singleflightDo("setting:"+key, func() (any, error) {
		if v, ok, hit := d.meta.getSetting(key); hit {
			return settingRes{val: v, ok: ok}, nil
		}
		var v string
		qerr := d.QueryRow(`SELECT value FROM settings WHERE key=$1`, key).Scan(&v)
		if qerr == sql.ErrNoRows {
			d.meta.setSetting(key, "", false)
			return settingRes{val: "", ok: false}, nil
		}
		if qerr != nil {
			return settingRes{}, qerr
		}
		d.meta.setSetting(key, v, true)
		return settingRes{val: v, ok: true}, nil
	})
	if err != nil {
		return "", false, err
	}
	sr := res.(settingRes)
	return sr.val, sr.ok, nil
}

// SetSetting upserts a setting value.
func (d *DB) SetSetting(key, value string) error {
	_, err := d.Exec(`
INSERT INTO settings(key, value) VALUES ($1, $2)
ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()`, key, value)
	if err == nil {
		d.meta.setSetting(key, value, true)
	} else {
		d.meta.invalidateSetting(key)
	}
	return err
}

// InsertSettingIfAbsent 只在 key 尚未存在时写入，已存在则原样保留并返回 inserted=false。
// 给 auth.password_hash 这类"只允许首次设置"的键用：判定落在数据库的主键约束上，
// 调用方先 GetSetting 再写的那种检查就只是快速失败路径——读出错或并发撞车时，
// 已有的值也不会被 ON CONFLICT DO UPDATE 顺手覆盖掉。
func (d *DB) InsertSettingIfAbsent(key, value string) (inserted bool, err error) {
	res, err := d.Exec(`
INSERT INTO settings(key, value) VALUES ($1, $2)
ON CONFLICT (key) DO NOTHING`, key, value)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n > 0 {
		d.meta.setSetting(key, value, true)
	}
	return n > 0, nil
}

// GetBool returns the boolean setting, or def when unset/unparseable.
func (d *DB) GetBool(key string, def bool) bool {
	v, ok, err := d.GetSetting(key)
	if err != nil || !ok {
		return def
	}
	return v == "true" || v == "1"
}

// SetBool stores a boolean setting as "true"/"false".
func (d *DB) SetBool(key string, val bool) error {
	if val {
		return d.SetSetting(key, "true")
	}
	return d.SetSetting(key, "false")
}
