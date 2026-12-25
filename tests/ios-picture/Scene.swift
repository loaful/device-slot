// The scene of the iOS picture measurement (scripts/record-ios-picture.sh): a
// feed that scrolls on every display refresh, so that no two screenshots are
// alike, above a band that changes its colour the moment a finger touches it.
// Nothing in it is a UIKit animation: WebDriverAgent would wait for one to end
// before it taps.
import UIKit
import notify

final class Band: UIView {
  private var lit = false
  override init(frame: CGRect) {
    super.init(frame: frame)
    backgroundColor = .blue
  }
  required init?(coder: NSCoder) { fatalError("no coder") }
  override func touchesBegan(_: Set<UITouch>, with _: UIEvent?) {
    lit.toggle()
    backgroundColor = lit ? .red : .blue
  }
}

final class Scene: UIViewController {
  private let feed = UIScrollView()
  private let band = Band()
  private var period: CGFloat = 1
  private var began = CACurrentMediaTime()
  private var link: CADisplayLink?
  private var landscape = false
  override var supportedInterfaceOrientations: UIInterfaceOrientationMask { landscape ? .landscapeRight : .portrait }

  override func viewDidLoad() {
    super.viewDidLoad()
    view.backgroundColor = .systemBackground
    feed.isUserInteractionEnabled = false
    feed.contentInsetAdjustmentBehavior = .never
    view.addSubview(feed)
    view.addSubview(band)
  }

  override func viewDidAppear(_ animated: Bool) {
    super.viewDidAppear(animated)
    let bandHeight: CGFloat = 160
    feed.frame = CGRect(x: 0, y: 0, width: view.bounds.width, height: view.bounds.height - bandHeight)
    band.frame = CGRect(x: 0, y: feed.frame.maxY, width: view.bounds.width, height: bandHeight)
    // Twelve cards, and as many of them again as fill the screen after the
    // last: the feed jumps back without a seam.
    let height: CGFloat = 220
    period = 12 * height
    let count = 12 + Int(ceil(feed.bounds.height / height)) + 1
    for i in 0..<count {
      feed.addSubview(card(i % 12, CGRect(x: 0, y: CGFloat(i) * height, width: view.bounds.width, height: height)))
    }
    feed.contentSize = CGSize(width: view.bounds.width, height: CGFloat(count) * height)
    let link = CADisplayLink(target: self, selector: #selector(tick))
    link.add(to: .main, forMode: .common)
    self.link = link
    // `simctl spawn <udid> notifyutil -p com.loaful.device-slot.scene.<what>`
    on("still") { $0.link?.isPaused = true }
    on("move") { $0.link?.isPaused = false }
    on("rotate") { scene in
      scene.landscape.toggle()
      scene.setNeedsUpdateOfSupportedInterfaceOrientations()
      scene.view.window?.windowScene?.requestGeometryUpdate(.iOS(interfaceOrientations: scene.supportedInterfaceOrientations))
    }
  }

  private func on(_ what: String, _ act: @escaping (Scene) -> Void) {
    var token: Int32 = 0
    notify_register_dispatch("com.loaful.device-slot.scene." + what, &token, .main) { [weak self] _ in self.map(act) }
  }

  override func viewDidLayoutSubviews() {
    super.viewDidLayoutSubviews()
    feed.frame = CGRect(x: 0, y: 0, width: view.bounds.width, height: view.bounds.height - 160)
    band.frame = CGRect(x: 0, y: feed.frame.maxY, width: view.bounds.width, height: 160)
  }

  @objc private func tick(_ link: CADisplayLink) {
    let y = CGFloat(link.timestamp - began) * 420
    feed.contentOffset = CGPoint(x: 0, y: y.truncatingRemainder(dividingBy: period))
  }

  private func card(_ n: Int, _ frame: CGRect) -> UIView {
    let card = UIView(frame: frame)
    card.backgroundColor = .secondarySystemBackground
    let photo = CAGradientLayer()
    photo.frame = CGRect(x: 16, y: 16, width: 110, height: 150)
    photo.cornerRadius = 12
    photo.colors = [
      UIColor(hue: CGFloat(n) / 12, saturation: 0.8, brightness: 0.9, alpha: 1).cgColor,
      UIColor(hue: CGFloat((n + 5) % 12) / 12, saturation: 0.7, brightness: 0.5, alpha: 1).cgColor,
    ]
    photo.endPoint = CGPoint(x: 1, y: 1)
    card.layer.addSublayer(photo)
    let title = UILabel(frame: CGRect(x: 142, y: 16, width: frame.width - 158, height: 26))
    title.font = .boldSystemFont(ofSize: 20)
    title.text = "Card \(n + 1): a headline"
    let body = UILabel(frame: CGRect(x: 142, y: 46, width: frame.width - 158, height: 130))
    body.font = .systemFont(ofSize: 15)
    body.numberOfLines = 0
    body.text = "The quick brown fox jumps over the lazy dog, \(n * 37) times out of \(n * 53 + 11), and then reads what was written here."
    let foot = UILabel(frame: CGRect(x: 16, y: 180, width: frame.width - 32, height: 20))
    foot.font = .systemFont(ofSize: 12)
    foot.textColor = .secondaryLabel
    foot.text = "\(n + 2) minutes ago · \(n * 7 + 3) comments"
    [title, body, foot].forEach(card.addSubview)
    return card
  }
}

final class SceneDelegate: UIResponder, UIWindowSceneDelegate {
  var window: UIWindow?
  func scene(_ scene: UIScene, willConnectTo _: UISceneSession, options _: UIScene.ConnectionOptions) {
    guard let scene = scene as? UIWindowScene else { return }
    window = UIWindow(windowScene: scene)
    window?.rootViewController = Scene()
    window?.makeKeyAndVisible()
  }
}

@main
final class App: UIResponder, UIApplicationDelegate {
  func application(_: UIApplication, didFinishLaunchingWithOptions _: [UIApplication.LaunchOptionsKey: Any]?) -> Bool {
    UIApplication.shared.isIdleTimerDisabled = true
    return true
  }
  func application(_: UIApplication, configurationForConnecting session: UISceneSession, options _: UIScene.ConnectionOptions) -> UISceneConfiguration {
    let c = UISceneConfiguration(name: nil, sessionRole: session.role)
    c.delegateClass = SceneDelegate.self
    return c
  }
}
