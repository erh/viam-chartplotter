# Removes a private-API call from flutter_webrtc's iOS source before Xcode
# compiles it. Called from the Podfile's post_install hook, which
# tool/ios-appauth.sh adds.
#
# flutter_webrtc opens the iOS screen-share picker by calling the private
# `buttonPressed:` selector on RPSystemBroadcastPickerView. This app never
# shares its screen, but App Store review scans the binary and rejects it on
# sight of the selector (Dec 2026).
#
# flutter_webrtc 1.6.3 fixed it upstream. The viam_sdk releases that allow that
# version (0.24+) need Flutter 3.41+, so once the app is there, delete this
# file and its hook in ios-appauth.sh.
module StripPrivateApi
  CALL = /
    ^[ \t]*SEL[ ]selector[ ]=[ ]NSSelectorFromString\(@"buttonPressed:"\);\n
    [ \t]*if[ ]\(\[picker[ ]respondsToSelector:selector\]\)[ ]\{\n
    [ \t]*\[picker[ ]performSelector:selector[ ]withObject:nil\];\n
    [ \t]*\}\n
  /x

  # Edits the plugin's copy in the pub cache, which `ios_dir/.symlinks` points
  # at. Raises if the selector survives, so a bad build stops here and not in
  # review. Running it again is a no-op.
  def self.run(ios_dir)
    plugin = File.join(ios_dir, '.symlinks', 'plugins', 'flutter_webrtc', 'ios')
    sources = Dir.glob(File.join(plugin, '**', '*.{h,m,mm,swift}'))
    raise "no flutter_webrtc sources under #{plugin}" if sources.empty?

    sources.each do |path|
      source = File.read(path, encoding: 'UTF-8')
      next unless source.include?('buttonPressed:')

      stripped = source.gsub(CALL, '')
      if stripped.include?('buttonPressed:')
        raise "#{path} still uses the private buttonPressed: selector; " \
              'flutter_webrtc changed, so update tool/ios-strip-private-api.rb'
      end
      File.write(path, stripped)
      puts "removed the private buttonPressed: call from #{File.basename(path)}"
    end
  end
end
