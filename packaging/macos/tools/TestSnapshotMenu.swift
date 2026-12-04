import Foundation

@main
struct TestSnapshotMenu {
    static func main() throws {
        let data = Data("""
        [
          {"snapshot_id":"snap_unlabeled", "state":"ready", "capture_mode":"vm", "label":"", "created_at":"2026-12-04T10:27:00Z"},
          {"snapshot_id":"snap_a", "state":"ready", "capture_mode":"vm", "label":"Demo", "created_at":"2026-12-04T10:25:00.123Z",
           "snapshot_version":{"name":"Demo","version":"snap_a","current":true}},
          {"snapshot_id":"snap_b", "state":"ready", "capture_mode":"vm", "label":"Demo", "created_at":"2026-12-04T10:25:00.123Z"},
          {"snapshot_id":"snap_c", "state":"ready", "capture_mode":"vm", "label":"Demo", "created_at":"2026-12-04T10:24:00Z",
           "snapshot_version":{"name":"Demo","version":"snap_c","current":false},
           "capture_summary":{"configuration":{"spec":{"resources":{"cpu_count":1,"memory_mib":512,"storage_gib":4}}}}},
          {"snapshot_id":"snap_unique", "state":"ready", "capture_mode":"vm", "label":"Database"}
        ]
        """.utf8)
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        let items = try decoder.decode([MachineSnapshot].self, from: data)
        let titles = MachineSnapshot.menuTitles(for: items)
        precondition(titles["snap_unlabeled"]?.hasPrefix("Snapshot · ") == true)
        precondition(titles["snap_unique"] == "Database")
        precondition(titles["snap_a"]?.hasSuffix(" (1)") == true)
        precondition(titles["snap_b"]?.hasSuffix(" (2)") == true)
        precondition(titles["snap_c"]?.hasPrefix("Demo · ") == true)
        precondition(Set(titles.values).count == items.count)
        precondition(titles.values.allSatisfy { !$0.contains("snap_") })
        precondition(items[0].displayVersion == nil)
        precondition(items[1].displayVersion?.hasPrefix("Current · ") == true)
        precondition(items[3].displayVersion != nil)
        precondition(items[3].displayVersion?.hasPrefix("Current · ") == false)
        precondition(items[3].size == "1 vCPU · 0.5 GiB · 4 GiB disk")
    }
}
