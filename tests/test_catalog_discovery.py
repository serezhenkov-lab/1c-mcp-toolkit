"""Offline checks for the optional client experiment, without a database."""
import contextlib
import io
import json
from pathlib import Path
import sys
import tempfile
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
from catalog_discovery_runtime import GROUPS, TASKS, dump, group, offer, trials, verify
from discovery_choice import select
from discovery_trials import read_plan


class DiscoveryTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.tools = {n: {'name': n, 'description': 'x', 'inputSchema': {'type': 'object'}}
                      for _, commands in TASKS.values() for n in commands}
        self.tools['get_metadata']['description'] = 'ю' * 38000
        (self.root / 'offer.json').write_text(dump(self.tools), encoding='utf-8')

    def invoke(self, trial, action, names=()):
        output = io.StringIO()
        with contextlib.redirect_stdout(output):
            select(self.root, trial, action, names)
        return output.getvalue()

    def view(self, trial, action):
        shown = self.invoke(trial, action)
        while shown.endswith('MORE\n'):
            shown = self.invoke(trial, 'more')
        self.assertTrue(shown.endswith('END OF OFFER\n'))

    def test_default_and_no_search(self):
        verify(self.tools)
        self.assertEqual(offer(self.tools), self.tools)
        self.assertEqual(offer(self.tools, enabled=True, supports=False), self.tools)
        self.assertEqual(offer(self.tools, enabled=True), GROUPS)
        with self.assertRaises(ValueError):
            offer(self.tools, enabled=True, requested='other')

    def test_cannot_skip_pages_or_rewrite_a_selection(self):
        self.assertTrue(self.invoke('01', 'open').endswith('MORE\n'))
        with self.assertRaises(ValueError):
            self.invoke('01', 'submit', ['execute_query'])
        self.view('01', 'more')
        self.invoke('01', 'submit', ['execute_query'])
        with self.assertRaises(ValueError):
            self.invoke('01', 'submit', ['get_metadata'])

    def test_visibility_and_catalog_drift(self):
        for trial, task, mode in trials():
            names = TASKS[task][1]
            self.view(trial, 'open')
            if mode == 'search' and trial != '02':
                for key in dict.fromkeys(map(group, names)):
                    self.view(trial, key)
            self.invoke(trial, 'submit', names)
        rows = read_plan(self.root, self.tools)
        self.assertEqual([r['trial'] for r in rows if not r['allowed']], ['02'])
        self.assertFalse(rows[1]['first'])
        self.assertEqual(rows[-1]['searches'], 2)
        changed = json.loads(dump(self.tools))
        changed['get_metadata']['inputSchema']['additionalProperties'] = False
        with self.assertRaises(ValueError):
            read_plan(self.root, changed)
        changed = dict(self.tools, replacement=self.tools['execute_query'])
        del changed['execute_query']
        with self.assertRaises(ValueError):
            read_plan(self.root, changed)
