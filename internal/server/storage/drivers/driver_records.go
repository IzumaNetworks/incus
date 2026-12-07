package drivers

// WithoutVolumeRecords returns a driver that acts on volumes without database records, as an
// interrupted transfer leaves them. A driver that keys project quotas on the volume record skips
// the quota.
func WithoutVolumeRecords(d Driver) Driver {
	dirDriver, ok := d.(*dir)
	if ok {
		return dirDriver.withoutGetVolID()
	}

	return d
}
