import 'package:flutter/material.dart';
import 'package:url_launcher/url_launcher.dart';

import 'settings.dart';

/// Served by the web app's GitHub Pages deploy (public/privacy.html). The
/// App Store listing uses the same address.
const String privacyPolicyUrl =
    'https://erh.github.io/viam-chartplotter/privacy.html';

/// Viam's own instructions for deleting an account. App Store guideline
/// 5.1.1(v) wants deletion reachable from an app that lets people sign up.
const String deleteAccountUrl =
    'https://docs.viam.com/organization/overview/#delete-your-account';

/// Version, safety note, data credits and the privacy policy. App Store
/// guideline 5.1.1(i) wants the policy reachable from inside the app, signed
/// in or not, so both the login screen and the map menu link here.
class AboutScreen extends StatelessWidget {
  const AboutScreen({super.key});

  static void open(BuildContext context) => Navigator.of(context).push(
        MaterialPageRoute<void>(builder: (_) => const AboutScreen()),
      );

  static Future<void> _launch(String url) =>
      launchUrl(Uri.parse(url), mode: LaunchMode.externalApplication);

  @override
  Widget build(BuildContext context) => Scaffold(
        appBar: AppBar(title: const Text('About and privacy')),
        body: ListView(
          children: [
            ListTile(
              title: const Text('Checkmate Chart Plotter'),
              subtitle: Text('Version ${Settings.instance.versionLabel}'),
            ),
            const ListTile(
              title: Text('Not a substitute for official charts'),
              subtitle: Text(
                  'Charts, depths, routes, weather and AIS can be wrong, late '
                  'or missing. Use official charts and keep a proper lookout.'),
            ),
            ListTile(
              title: const Text('Privacy policy'),
              trailing: const Icon(Icons.open_in_new),
              onTap: () => _launch(privacyPolicyUrl),
            ),
            ListTile(
              title: const Text('Viam account'),
              subtitle: const Text(
                  'Your sign-in belongs to Viam. Manage it at app.viam.com.'),
              trailing: const Icon(Icons.open_in_new),
              onTap: () => _launch('https://app.viam.com'),
            ),
            ListTile(
              title: const Text('Delete your Viam account'),
              subtitle: const Text(
                  'Viam deletes accounts on request. Opens the instructions.'),
              trailing: const Icon(Icons.open_in_new),
              onTap: () => _launch(deleteAccountUrl),
            ),
            const ListTile(
              title: Text('Data sources'),
              subtitle: Text(
                  'Charts and tides: NOAA. Map data: © OpenStreetMap '
                  'contributors. Satellite: Esri, Maxar, Earthstar '
                  'Geographics. Forecasts: Open-Meteo and NOAA.'),
            ),
            ListTile(
              title: const Text('Open source licenses'),
              trailing: const Icon(Icons.chevron_right),
              onTap: () => showLicensePage(
                context: context,
                applicationName: 'Checkmate Chart Plotter',
                applicationVersion: Settings.instance.versionLabel,
              ),
            ),
          ],
        ),
      );
}
