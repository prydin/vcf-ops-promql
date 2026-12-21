package storage

import "strings"

// total is the instance that Ops uses for the sum or average of the others.
const total = "Aggregate of all instances"

// splitInstance takes a full stat key apart. The instance in the first segment
// is used as it is: virtualDisk:scsi0:0|usage is instance scsi0:0 of
// virtualDisk|usage. Deeper ones keep their segment's name, so that two keys
// never end up with the same instance: diskspace:98|snapshot:s-1|used is
// instance 98|snapshot:s-1 of diskspace|snapshot|used.
func splitInstance(key string) (base, instance string) {
	if !strings.Contains(key, ":") {
		return key, ""
	}
	segments := strings.Split(key, "|")
	var found []string
	for i, s := range segments {
		name, inst, ok := strings.Cut(s, ":")
		if !ok {
			continue
		}
		segments[i] = name
		if i > 0 {
			inst = s
		}
		found = append(found, inst)
	}
	return strings.Join(segments, "|"), strings.Join(found, "|")
}
