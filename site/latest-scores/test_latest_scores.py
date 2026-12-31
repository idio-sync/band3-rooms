import unittest

import latest_scores as ls


def row(t, pid, song, role, score, **more):
    return dict({"_id": {"$oid": "%08x" % t + "0" * 16}, "pid": pid, "song_id": song,
                 "role_id": role, "score": score, "stars": 5, "notespct": 99, "diff_id": 4}, **more)


class LatestScores(unittest.TestCase):
    def test_uri(self):
        for line in ("MONGOCONNECTIONSTRING='mongodb+srv://a:b@c/?x=1'", 'MONGOCONNECTIONSTRING="mongodb+srv://a:b@c/?x=1"',
                     "MONGOCONNECTIONSTRING=mongodb+srv://a:b@c/?x=1"):
            self.assertEqual(ls.uri_from_env("A=1\n" + line + "\nB=2\n"), "mongodb+srv://a:b@c/?x=1")
        self.assertRaises(ValueError, ls.uri_from_env, "A=1\n")

    def test_first_run_uses_the_rows_times(self):
        rows = [row(1000, 1, 7, 2, 50), row(5000, 1, 8, 2, 60)]
        s = ls.update(None, rows, 9000)
        self.assertEqual(s["events"], [[5000, "1/8/2"], [1000, "1/7/2"]])

    def test_only_a_higher_score_moves_up(self):
        rows = [row(1000, 1, 7, 2, 50), row(5000, 1, 8, 2, 60)]
        s = ls.update(None, rows, 9000)
        self.assertEqual(ls.update(s, rows, 9100), s)
        rows[0]["score"] = 70
        s = ls.update(s, rows, 9200)
        self.assertEqual(s["events"], [[9200, "1/7/2"], [5000, "1/8/2"]])

    def test_a_first_score_on_an_empty_board(self):
        s = ls.update(None, [], 100)
        self.assertEqual(ls.update(s, [row(150, 1, 7, 2, 5)], 200)["events"], [[150, "1/7/2"]])

    def test_deleted_rows_go(self):
        s = ls.update(None, [row(1000, 1, 7, 2, 50)], 9000)
        self.assertEqual(ls.update(s, [], 9100), {"scores": {}, "events": []})

    def test_battle_rows_are_left_out(self):
        battle = {"_id": {"$oid": "0" * 24}, "pid": 1, "battle_id": 3, "score": 9}
        self.assertEqual(ls.update(None, [battle], 10)["events"], [])
        self.assertEqual(ls.recent({"events": []}, [battle], {}), [])

    def test_parts_of_a_play_are_together(self):
        rows = [row(1000, 1, 7, 10, 90), row(1001, 1, 7, 2, 50), row(1001, 2, 7, 10, 90), row(3000, 1, 7, 0, 20)]
        got = ls.recent(ls.update(None, rows, 9000), rows, {1: "Ann"})
        self.assertEqual([(p["name"], p["time"], [x["role"] for x in p["parts"]]) for p in got],
                         [("Ann", 3000, [0]), ("Ann", 1001, [2, 10]), ("Unnamed Player", 1001, [10])])
        self.assertNotIn("pid", got[0])

    def test_limits(self):
        rows = [row(1000 + i * 1000, 1, 1 + i, 2, 5) for i in range(100)]
        s = ls.update(None, rows, 999999)
        self.assertEqual(len(s["events"]), ls.KEEP)
        self.assertEqual(len(ls.recent(s, rows, {})), ls.SHOW)
        # the ones past the limit aren't new again next time
        self.assertEqual(ls.update(s, rows, 9999999), s)


if __name__ == "__main__":
    unittest.main()
