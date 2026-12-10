import importlib.util
from pathlib import Path
import unittest


spec = importlib.util.spec_from_file_location(
    "sync_runtime_secret", Path(__file__).with_name("sync-runtime-secret.py")
)
sync = importlib.util.module_from_spec(spec)
spec.loader.exec_module(sync)


class StartupConfigurationTests(unittest.TestCase):
    def setUp(self):
        self.environment = {
            "AWS_ACCESS_KEY_ID": "access-example",
            "AWS_SECRET_ACCESS_KEY": "secret-example",
            "AWS_REGION": "eu-central-1",
            "MACRO_TERMINAL_SECRETS_ARN": "reference-example",
            "MACRO_TERMINAL_DATABASE_HOST": "postgres",
            "MACRO_TERMINAL_REDIS_URL": "redis://redis:6379/0",
            "MACRO_TERMINAL_DATABASE_PASSWORD": "must-stay-in-aws",
            "MACRO_TERMINAL_AI_API_KEY": "must-stay-in-aws",
            "MACRO_TERMINAL_AUTH_OTP_HMAC_SECRET": "must-stay-in-aws",
            "UNRELATED_NEW_VALUE": "must-not-be-copied",
        }

    def compose(self):
        return {
            "services": {
                name: {"environment": dict(self.environment)}
                for name in ("api", "worker")
            }
        }

    def test_only_bootstrap_credentials_and_reference_enter_secret(self):
        bootstrap, configuration = sync.application_environment(self.compose())
        self.assertEqual(set(bootstrap), set(sync.BOOTSTRAP_KEYS))
        self.assertEqual(configuration, {
            "AWS_REGION": "eu-central-1",
            "MACRO_TERMINAL_DATABASE_HOST": "postgres",
            "MACRO_TERMINAL_REDIS_URL": "redis://redis:6379/0",
        })
        self.assertTrue(set(bootstrap).isdisjoint(configuration))

    def test_missing_bootstrap_fails_before_mutation(self):
        for key in (*sync.BOOTSTRAP_KEYS, "AWS_REGION"):
            with self.subTest(key=key):
                compose = self.compose()
                for service in compose["services"].values():
                    service["environment"][key] = ""
                with self.assertRaises(sync.SyncError):
                    sync.application_environment(compose)

    def test_divergent_or_unresolved_environments_are_rejected(self):
        compose = self.compose()
        compose["services"]["worker"]["environment"]["AWS_REGION"] = "different"
        unresolved = self.compose()
        for service in unresolved["services"].values():
            service["environment"]["AWS_REGION"] = None
        for candidate in (compose, unresolved):
            with self.assertRaises(sync.SyncError):
                sync.application_environment(candidate)

    def test_url_credentials_cannot_enter_configmap(self):
        for key, value in (
            ("MACRO_TERMINAL_REDIS_URL", "redis://user:password@redis:6379/0"),
            ("OTEL_EXPORTER_OTLP_ENDPOINT", "https://collector/?api-key=private"),
        ):
            with self.subTest(key=key):
                compose = self.compose()
                for service in compose["services"].values():
                    service["environment"][key] = value
                with self.assertRaises(sync.SyncError):
                    sync.application_environment(compose)


if __name__ == "__main__":
    unittest.main()
