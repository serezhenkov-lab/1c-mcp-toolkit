import unittest

from pydantic import ValidationError

from onec_mcp_toolkit_proxy.mcp_handler import _list_channel_tools
from onec_mcp_toolkit_proxy.server import routes
from onec_mcp_toolkit_proxy.tools import GetScreenshotParams


class ToolkitCoreTests(unittest.IsolatedAsyncioTestCase):
    async def test_core_tools_and_routes(self):
        names = {tool.name for tool in await _list_channel_tools()}
        paths = {getattr(route, "path", "") for route in routes}
        self.assertFalse(any(name.startswith("test_") for name in names))
        self.assertFalse(any(path.startswith("/api/test_") for path in paths))
        for name in ("execute_code", "execute_query", "set_approval_mode", "get_screenshot"):
            self.assertIn(name, names)
            self.assertIn("/api/" + name, paths)
        self.assertNotIn("submit_for_deanonymization", names)
        self.assertTrue({"/api/deanonymize", "/api/submit_for_deanonymization",
                         "/1c/anonymization_mappings"}.isdisjoint(paths))
        self.assertTrue({"execute_code_operation", "get_operation"} <= names)

    def test_screenshot_accepts_current_window_only(self):
        self.assertEqual(GetScreenshotParams(target="toolkit").target, "toolkit")
        self.assertIsNone(GetScreenshotParams().target)
        for args in ({"target": "test_client"}, {"session_id": "previous-session"}):
            with self.subTest(args=args), self.assertRaises(ValidationError):
                GetScreenshotParams(**args)
