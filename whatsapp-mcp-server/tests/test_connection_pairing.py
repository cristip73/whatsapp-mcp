"""connection tool: what the agent sees on status / pair / reconnect.

Uses a real local HTTP server as a fake bridge (no WhatsApp, no real numbers).
"""
import json
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer

import whatsapp


class FakeBridge:
    """Serves canned JSON per path; records the requests it got."""

    def __init__(self):
        self.responses = {}  # path -> (status, body)
        self.requests = []
        bridge = self

        class Handler(BaseHTTPRequestHandler):
            def _reply(self):
                length = int(self.headers.get("Content-Length") or 0)
                body = self.rfile.read(length) if length else b""
                bridge.requests.append((self.command, self.path, body))
                status, payload = bridge.responses.get(self.path, (404, {"error": "no route"}))
                data = payload if isinstance(payload, bytes) else json.dumps(payload).encode()
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            do_GET = _reply
            do_POST = _reply

            def log_message(self, *args):
                pass

        self.server = HTTPServer(("127.0.0.1", 0), Handler)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)

    def __enter__(self):
        self.thread.start()
        return self

    def __exit__(self, *exc):
        self.server.shutdown()
        self.server.server_close()

    @property
    def base(self):
        return f"http://127.0.0.1:{self.server.server_address[1]}/api"


class PairingTests(unittest.TestCase):
    def setUp(self):
        self.old_base = whatsapp.WHATSAPP_API_BASE_URL
        whatsapp._new_codes_by_phone.clear()
        whatsapp._phone_reached_bridge = False
        self.bridge = FakeBridge().__enter__()
        whatsapp.WHATSAPP_API_BASE_URL = self.bridge.base

    def tearDown(self):
        self.bridge.__exit__(None, None, None)
        whatsapp.WHATSAPP_API_BASE_URL = self.old_base
        whatsapp._new_codes_by_phone.clear()
        whatsapp._phone_reached_bridge = False

    # --- pair, new bridge ---------------------------------------------------

    def test_pair_new_bridge_passes_contract_fields_and_guidance(self):
        self.bridge.responses["/api/pair"] = (200, {
            "success": True, "code": "ABCD-EFGH", "reused": False, "age_sec": 0,
            "expires_in_sec": 160, "message": "code issued",
        })
        out = whatsapp.pair("40700000000")
        self.assertTrue(out["success"])
        self.assertEqual(out["code"], "ABCD-EFGH")
        self.assertIs(out["reused"], False)
        self.assertEqual(out["age_sec"], 0)
        self.assertEqual(out["expires_in_sec"], 160)
        self.assertIn("do not call pair for that", out["guidance"])
        self.assertIn("same number", out["guidance"])
        self.assertIn("A new code cancels the previous one", out["guidance"])
        self.assertIn("4 linked devices", out["guidance"])
        self.assertIn("few hours", out["guidance"])
        self.assertIn("Link with phone number instead", out["phone_steps"])
        self.assertEqual(out["new_codes_last_hour"], 1)
        self.assertNotIn("warning", out)
        method, path, body = self.bridge.requests[-1]
        self.assertEqual((method, path), ("POST", "/api/pair"))
        self.assertEqual(json.loads(body), {"phone": "40700000000"})

    def test_pair_reused_code_is_not_counted_as_new(self):
        self.bridge.responses["/api/pair"] = (200, {
            "success": True, "code": "ABCD-EFGH", "reused": False, "age_sec": 0, "expires_in_sec": 160,
        })
        whatsapp.pair("40700000000")
        self.bridge.responses["/api/pair"] = (200, {
            "success": True, "code": "ABCD-EFGH", "reused": True, "age_sec": 40, "expires_in_sec": 120,
        })
        out = whatsapp.pair("40700000000")
        self.assertIs(out["reused"], True)
        self.assertEqual(out["age_sec"], 40)
        self.assertEqual(out["expires_in_sec"], 120)
        self.assertNotIn("new_codes_last_hour", out)
        self.assertEqual(len(whatsapp._new_codes_by_phone["40700000000"]), 1)

    def test_third_new_code_in_an_hour_carries_stop_warning(self):
        self.bridge.responses["/api/pair"] = (200, {
            "success": True, "code": "AAAA-BBBB", "reused": False, "age_sec": 0, "expires_in_sec": 160,
        })
        first = whatsapp.pair("40700000000")
        second = whatsapp.pair("40700000000")
        third = whatsapp.pair("+40 700 000 000")  # same digits, other formatting
        self.assertNotIn("warning", first)
        self.assertNotIn("warning", second)
        self.assertEqual(third["new_codes_last_hour"], 3)
        self.assertIn("STOP", third["warning"])
        self.assertIn("few hours", third["warning"])

    # --- pair, old bridge (before the reuse contract) -------------------------

    def test_pair_old_bridge_drops_fixed_expiry_and_does_not_crash(self):
        self.bridge.responses["/api/pair"] = (200, {
            "success": True, "code": "ABCD-EFGH", "expires_in_sec": 150,
            "instructions": "On the phone: ...",
        })
        out = whatsapp.pair("40700000000")
        self.assertTrue(out["success"])
        self.assertEqual(out["code"], "ABCD-EFGH")
        self.assertIsNone(out["expires_in_sec"])
        self.assertNotIn("reused", out)
        self.assertNotIn("instructions", out)
        self.assertIn("NEW code", out["guidance"])
        self.assertIn("show this same code again", out["guidance"])

    def test_pair_failure_passes_message_and_next_step(self):
        self.bridge.responses["/api/pair"] = (503, {
            "success": False, "message": "bridge is restarting after a logout; try again in about a minute",
        })
        out = whatsapp.pair("40700000000")
        self.assertFalse(out["success"])
        self.assertIn("restarting", out["message"])
        self.assertIn("about a minute", out["next_step"])

    def test_pair_non_json_answer(self):
        self.bridge.responses["/api/pair"] = (502, b"<html>bad gateway</html>")
        out = whatsapp.pair("40700000000")
        self.assertFalse(out["success"])
        self.assertIn("HTTP 502", out["message"])

    def test_pair_bridge_unreachable(self):
        whatsapp.WHATSAPP_API_BASE_URL = "http://127.0.0.1:9/api"
        out = whatsapp.pair("40700000000")
        self.assertFalse(out["success"])
        self.assertIn("Bridge unreachable", out["message"])

    # --- status ---------------------------------------------------------------

    def test_status_passes_pairing_object_and_hint(self):
        pairing = {"state": "code_issued", "code_age_sec": 30, "last_event": "code issued", "last_event_age_sec": 30}
        self.bridge.responses["/api/status"] = (200, {
            "connected": True, "logged_in": False, "own_jid": "", "pairing": pairing,
        })
        out = whatsapp.connection_status()
        self.assertEqual(out["pairing"], pairing)
        self.assertIn("show the code you already gave", out["hint"])

    def test_status_old_bridge_without_pairing(self):
        self.bridge.responses["/api/status"] = (200, {"connected": False, "logged_in": False, "own_jid": ""})
        out = whatsapp.connection_status()
        self.assertNotIn("pairing", out)
        self.assertIn("call pair once", out["hint"])

    def test_status_linked_has_no_hint(self):
        self.bridge.responses["/api/status"] = (200, {"connected": True, "logged_in": True, "own_jid": "x"})
        self.assertNotIn("hint", whatsapp.connection_status())

    # --- qr -------------------------------------------------------------------

    def test_qr_new_bridge_passes_fields_and_guidance(self):
        self.bridge.responses["/api/qr"] = (200, {
            "success": True, "qr": "2@abc,def", "image_path": "/tmp/wa-qr/current.png",
            "text_qr": "#### QR ####", "expires_in_sec": 58, "refs_left": 5, "message": "qr ready",
        })
        out = whatsapp.qr()
        self.assertTrue(out["success"])
        self.assertEqual(out["image_path"], "/tmp/wa-qr/current.png")
        self.assertEqual(out["markdown"], "![QR](/tmp/wa-qr/current.png)")
        self.assertEqual(out["expires_in_sec"], 58)
        self.assertEqual(out["refs_left"], 5)
        self.assertNotIn("text_qr", out)  # QR keys must not reach the conversation
        self.assertNotIn("qr", out)  # raw ref string is not useful to the agent
        self.assertIn("absolute path", out["guidance"])
        self.assertIn("Never paste the QR as text", out["guidance"])
        self.assertIn("call action='qr' again", out["guidance"])
        self.assertIn("tell them the result", out["guidance"])
        self.assertIn("Do NOT choose", out["phone_steps"])
        method, path, _ = self.bridge.requests[-1]
        self.assertEqual((method, path), ("POST", "/api/qr"))

    def test_qr_without_image_is_an_error_not_a_text_fallback(self):
        self.bridge.responses["/api/qr"] = (200, {
            "success": True, "image_path": "", "text_qr": "#### QR ####",
            "expires_in_sec": 60, "refs_left": 6,
        })
        out = whatsapp.qr()
        self.assertFalse(out["success"])
        self.assertNotIn("text_qr", out)
        self.assertIn("pair", out["next_step"])

    def test_qr_guidance_requires_another_screen_via_t3_web(self):
        self.bridge.responses["/api/qr"] = (200, {
            "success": True, "image_path": "/tmp/wa-qr/current.png", "text_qr": "x",
            "expires_in_sec": 60, "refs_left": 6,
        })
        guidance = whatsapp.qr()["guidance"]
        self.assertIn("https://app.t3.codes/", guidance)
        self.assertIn("DIFFERENT screen", guidance)
        self.assertIn("your T3 password", guidance)
        self.assertIn("after they confirm", guidance)

    def test_qr_old_bridge_404_points_to_pair(self):
        # no /api/qr route on the fake bridge -> 404, like a bridge from before the QR API
        out = whatsapp.qr()
        self.assertFalse(out["success"])
        self.assertIs(out["qr_supported"], False)
        self.assertIn("action='pair'", out["message"])

    def test_qr_failure_already_linked(self):
        self.bridge.responses["/api/qr"] = (409, {"success": False, "message": "already linked; nothing to pair"})
        out = whatsapp.qr()
        self.assertFalse(out["success"])
        self.assertIn("Already linked", out["next_step"])

    def test_status_qr_shown_passes_fields_and_hint(self):
        pairing = {"state": "qr_shown", "qr_expires_in_sec": 15, "refs_left": 3,
                   "last_event": "qr shown", "last_event_age_sec": 5}
        self.bridge.responses["/api/status"] = (200, {
            "connected": True, "logged_in": False, "own_jid": "", "pairing": pairing,
        })
        out = whatsapp.connection_status()
        self.assertEqual(out["pairing"], pairing)
        self.assertIn("QR is on screen", out["hint"])

    def test_phone_reached_bridge_fallback_on_last_event(self):
        # bridge from 23 Oct morning: no phone_reached_bridge field, only last_event
        self.bridge.responses["/api/status"] = (200, {
            "connected": True, "logged_in": False, "own_jid": "",
            "pairing": {"state": "idle", "code_age_sec": None, "last_event": "notification received",
                        "last_event_age_sec": 3},
        })
        status = whatsapp.connection_status()
        self.assertIn("action='qr'", status["hint"])
        self.bridge.responses["/api/pair"] = (200, {
            "success": True, "code": "WXYZ-1234", "reused": False, "age_sec": 0, "expires_in_sec": 160,
        })
        out = whatsapp.pair("40700000000")
        self.assertIn("action='qr'", out["warning"])

    def test_phone_reached_bridge_field_steers_to_qr(self):
        # new bridge: explicit field, last_event already overwritten by a later event
        self.bridge.responses["/api/status"] = (200, {
            "connected": True, "logged_in": False, "own_jid": "",
            "pairing": {"state": "idle", "phone_reached_bridge": True,
                        "last_event": "login socket closed by server after 162s", "last_event_age_sec": 2},
        })
        self.assertIn("action='qr'", whatsapp.connection_status()["hint"])
        self.bridge.responses["/api/pair"] = (200, {
            "success": True, "code": "WXYZ-1234", "reused": False, "age_sec": 0, "expires_in_sec": 160,
        })
        self.assertIn("action='qr'", whatsapp.pair("40700000000")["warning"])

    def test_phone_reached_bridge_false_wins_over_last_event(self):
        self.bridge.responses["/api/status"] = (200, {
            "connected": True, "logged_in": False, "own_jid": "",
            "pairing": {"state": "idle", "phone_reached_bridge": False,
                        "last_event": "notification received", "last_event_age_sec": 2},
        })
        self.assertNotIn("reached this bridge", whatsapp.connection_status()["hint"])
        self.assertFalse(whatsapp._phone_reached_bridge)

    def test_pair_guidance_recommends_qr_and_switch_rule(self):
        self.bridge.responses["/api/pair"] = (200, {
            "success": True, "code": "ABCD-EFGH", "reused": False, "age_sec": 0, "expires_in_sec": 160,
        })
        out = whatsapp.pair("40700000000")
        self.assertIn("action='qr' is the recommended way", out["guidance"])
        self.assertIn("notification received", out["guidance"])


    # --- reconnect --------------------------------------------------------------

    def test_reconnect_on_unlinked_bridge_points_to_pair(self):
        self.bridge.responses["/api/reconnect"] = (500, {
            "success": False, "message": "not logged in - restart bridge and scan QR code",
        })
        out = whatsapp.reconnect()
        self.assertFalse(out["success"])
        self.assertIn("action='pair'", out["message"])
        self.assertNotIn("scan QR", out["message"])

    def test_reconnect_failure_checks_status_when_message_is_unknown(self):
        self.bridge.responses["/api/reconnect"] = (500, {"success": False, "message": "something else"})
        self.bridge.responses["/api/status"] = (200, {"connected": False, "logged_in": False, "own_jid": ""})
        out = whatsapp.reconnect()
        self.assertIn("action='pair'", out["message"])

    def test_reconnect_success_passes_through(self):
        self.bridge.responses["/api/reconnect"] = (200, {"success": True, "message": "already connected"})
        self.assertEqual(whatsapp.reconnect(), {"success": True, "message": "already connected"})


    # --- follow-up after a QR or code (3 Nov 2026: QR shown, never checked) ---

    def _status_with_event(self, event, age=1200, state="idle", **extra):
        pairing = {"state": state, "last_event": event, "last_event_age_sec": age}
        pairing.update(extra)
        self.bridge.responses["/api/status"] = (200, {
            "connected": False, "logged_in": False, "own_jid": "", "pairing": pairing,
        })
        return whatsapp.connection_status()["hint"]

    def test_follow_up_rule_is_in_every_guidance(self):
        for text in (whatsapp.QR_GUIDANCE, whatsapp.PAIR_GUIDANCE, whatsapp.PAIR_GUIDANCE_OLD_BRIDGE):
            self.assertIn(whatsapp.PAIRING_FOLLOW_UP, text)
        self.assertIn("NEXT turn", whatsapp.PAIRING_FOLLOW_UP)
        self.assertIn("unrelated", whatsapp.PAIRING_FOLLOW_UP)
        self.assertNotIn("until logged_in is true", whatsapp.QR_GUIDANCE)

    def test_closed_by_server_asks_the_phone_and_claims_no_cause(self):
        hint = self._status_with_event("login socket closed by server after 162s", age=1200)
        self.assertIn("about 20 min ago", hint)
        self.assertIn("cannot tell whether the QR was scanned", hint)
        self.assertIn("do not say which", hint)
        self.assertIn("Can't link new devices right now", hint)

    def test_socket_lost_silently_reads_like_a_closed_window(self):
        hint = self._status_with_event("login socket lost without a close event after 90s", age=30)
        self.assertIn("linking window closed without a link", hint)

    def test_ban_kept_in_the_close_reason_sends_to_setup_owner(self):
        hint = self._status_with_event("login socket closed by bridge (temporary ban) after 40s")
        self.assertIn("not by the user", hint)
        self.assertIn("whoever set up this agent", hint)

    def test_passkey_and_outdated_send_to_setup_owner(self):
        for ev in ("passkey required (unsupported)", "login socket closed by bridge (client outdated) after 5s",
                   "login socket closed by bridge (connect failure) after 5s"):
            self.assertIn("whoever set up this agent", self._status_with_event(ev))

    def test_pair_error_is_not_blamed_on_whatsapp_or_user(self):
        hint = self._status_with_event("pair error: failed to store device")
        self.assertIn("status does not say why", hint)
        self.assertIn("not the user's fault", hint)
        self.assertNotIn("failed to store", hint)  # raw error text is not copied

    def test_pair_success_without_login_is_unclear_not_reconnect(self):
        hint = self._status_with_event("pair success")
        self.assertIn("result is unclear", hint)
        self.assertIn("Do not call reconnect", hint)

    def test_explicit_end_wins_over_code_to_qr_advice(self):
        hint = self._status_with_event("pair error: x", phone_reached_bridge=True)
        self.assertIn("hit an error at the last step", hint)

    def test_routine_close_falls_back_to_normal_hint(self):
        hint = self._status_with_event("login socket closed by bridge (new code requested) after 3s", state="code_issued")
        self.assertIn("show the code you already gave", hint)

    def test_qr_on_screen_still_says_wait(self):
        hint = self._status_with_event("qr served", age=10, state="qr_shown")
        self.assertIn("A QR is on screen", hint)

    def test_unreadable_bridge_means_unknown_not_failed(self):
        self.bridge.responses["/api/status"] = (500, {"error": "boom"})
        out = whatsapp.connection_status()
        self.assertIn("error", out)
        self.assertIn("UNKNOWN", out["hint"])
        self.assertIn("do not tell the user that linking failed", out["hint"])
    def test_explicit_problem_wins_while_qr_is_on_screen(self):
        for ev in ("passkey required (unsupported)", "qr scanned without multidevice",
                   "passkey error: something"):
            hint = self._status_with_event(ev, age=10, state="qr_shown")
            self.assertNotIn("A QR is on screen", hint, ev)

    def test_passkey_notification_alone_is_not_a_stop(self):
        hint = self._status_with_event("passkey notification received", age=5, state="code_issued",
                                       phone_reached_bridge=False)
        self.assertNotIn("not by the user", hint)
        self.assertIn("show the code you already gave", hint)

    def test_logged_out_close_reason_reads_like_a_closed_window(self):
        hint = self._status_with_event("login socket closed by bridge (logged out) after 12s")
        self.assertIn("linking window closed", hint)
    def test_old_bridge_passkey_notification_is_not_code_progress(self):
        # old bridge: no phone_reached_bridge field, only last_event
        self.bridge.responses["/api/status"] = (200, {
            "connected": True, "logged_in": False, "own_jid": "",
            "pairing": {"state": "code_issued", "last_event": "passkey notification received", "last_event_age_sec": 3},
        })
        hint = whatsapp.connection_status()["hint"]
        self.assertNotIn("reached this bridge", hint)
        self.assertFalse(whatsapp._phone_reached_bridge)
        self.bridge.responses["/api/pair"] = (200, {
            "success": True, "code": "WXYZ-1234", "reused": False, "age_sec": 0, "expires_in_sec": 160,
        })
        self.assertNotIn("still failed", whatsapp.pair("40700000000").get("warning", ""))

if __name__ == "__main__":
    unittest.main()

